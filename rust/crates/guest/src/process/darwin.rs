//! Darwin has no pidfd or parent-death signal. Each child belongs to a
//! private supervisor, and only that supervisor can signal the unreaped
//! child. The caller can request termination only via the control socket.
#![allow(
    clippy::disallowed_methods,
    reason = "native supervisor handshake and wait must outlive cancellation of the caller"
)]
mod platform;
mod protocol;
mod supervisor;

use super::*;
use nix::{
    errno::Errno,
    sys::wait::{WaitStatus, waitpid},
    unistd::Pid,
};
use protocol::{START_FAILED, Start};
use std::{
    net::Shutdown,
    os::{fd::OwnedFd, unix::net::UnixStream},
};
pub use supervisor::run_supervisor_if_requested;

struct Control {
    stream: Option<UnixStream>,
    killed: bool,
}
#[derive(Clone)]
pub struct Process {
    control: Arc<Mutex<Control>>,
    done: watch::Receiver<Option<Result<Exit>>>,
}

impl Process {
    pub async fn wait(&self, ctx: &Context) -> Result<Exit> {
        observe(ctx, self.done.clone()).await
    }
    pub(super) fn terminate(&self) -> Result<()> {
        let mut control = self.control.lock().map_err(|_| Error::OwnershipUncertain)?;
        if !control.killed
            && let Some(stream) = control.stream.as_ref()
        {
            match stream.shutdown(Shutdown::Write) {
                Ok(()) => (),
                Err(e) if e.kind() == io::ErrorKind::NotConnected => (),
                Err(e) => return Err(e.into()),
            }
            control.killed = true;
        }
        Ok(())
    }
    pub async fn kill(&self, ctx: &Context) -> Result<Exit> {
        check(ctx)?;
        self.terminate()?;
        self.wait(ctx).await
    }
    pub fn contain(&self, ctx: &Context) -> Result<()> {
        check(ctx)?;
        Err(Error::Unsupported)
    }
}
pub(super) struct Owner {
    supervisor: Pid,
    control: Arc<Mutex<Control>>,
    done: watch::Sender<Option<Result<Exit>>>,
}
impl Owner {
    pub(super) fn reap(self) -> Result<Exit> {
        let result = self.wait();
        self.done.send_replace(Some(result.clone()));
        result
    }
    fn wait(&self) -> Result<Exit> {
        // If wait fails the supervisor may still exist. Keep the socket live
        // so repeated Kill calls can still request termination.
        let status = wait_code(self.supervisor).map_err(|_| Error::OwnershipUncertain)?;
        let stream = self
            .control
            .lock()
            .map_err(|_| Error::OwnershipUncertain)?
            .stream
            .take()
            .ok_or(Error::OwnershipUncertain)?;
        let code = protocol::reaped(&stream, status).ok_or(Error::OwnershipUncertain)?;
        Ok(Exit { reaped: true, code })
    }
}

fn wait_code(pid: Pid) -> nix::Result<i32> {
    loop {
        match waitpid(pid, None) {
            Ok(WaitStatus::Exited(_, code)) => return Ok(code),
            Ok(WaitStatus::Signaled(..)) => return Ok(-1),
            Err(Errno::EINTR) | Ok(_) => continue,
            Err(e) => return Err(e),
        }
    }
}

pub(super) fn require_anonymous_pipe(fd: &OwnedFd) -> Result<()> {
    if platform::anonymous_pipe(fd)? {
        Ok(())
    } else {
        Err(Error::Unsupported)
    }
}

pub(super) fn start(
    ctx: &Context,
    spec: Spec,
    _bound: bool,
    private: Option<OwnedFd>,
) -> Result<(Process, Owner, bool)> {
    let result = check(ctx)
        .and_then(|_| spec.validate())
        .and_then(|_| platform::spawn_supervisor(ctx, spec, private.as_ref()));
    let released = private.is_none_or(|fd| nix::unistd::close(fd).is_ok());
    if result.is_err() && !released {
        return Err(Error::OwnershipUncertain);
    }
    let (supervisor, stream, closed) = result?;
    let closed = closed && released;
    let phase = protocol::start_receipt(&stream, closed);
    if phase == Start::Failed {
        let status = wait_code(supervisor);
        let released = nix::unistd::close(stream).is_ok();
        return if status == Ok(START_FAILED) && released && closed {
            Err(io::Error::other("guestprocess: launch: child start failed").into())
        } else {
            Err(Error::OwnershipUncertain)
        };
    }
    let control = Arc::new(Mutex::new(Control {
        stream: Some(stream),
        killed: false,
    }));
    let (send, done) = watch::channel(None);
    let process = Process {
        control: control.clone(),
        done,
    };
    if phase != Start::Confirmed {
        let _ = process.terminate();
    }
    Ok((
        process,
        Owner {
            supervisor,
            control,
            done: send,
        },
        phase == Start::Confirmed,
    ))
}
fn spawn(ctx: &Context, spec: Spec, bound: bool) -> Result<Process> {
    check(ctx)?;
    spec.validate()?;
    let permit = if bound {
        Some(SLOTS.try_acquire().map_err(|_| Error::SupervisorBudget)?)
    } else {
        None
    };
    let ctx = ctx.clone();
    let (sender, ready) = std::sync::mpsc::sync_channel(1);
    std::thread::Builder::new()
        .name("guest-supervisor".into())
        .spawn(move || {
            let uncertain = match start(&ctx, spec, bound, None) {
                Ok((process, owner, confirmed)) => {
                    if confirmed {
                        if let Err(lost) = sender.send(Ok(process))
                            && let Ok(handle) = lost.0
                        {
                            let _ = handle.terminate();
                        }
                    } else {
                        let _ = sender.send(Err(Error::OwnershipUncertain));
                    }
                    let reaped = owner.reap();
                    !confirmed || reaped.is_err()
                }
                Err(error) => {
                    if matches!(error, Error::OwnershipUncertain) {
                        if let Some(slot) = permit {
                            slot.forget();
                        }
                    } else {
                        drop(permit);
                    }
                    let _ = sender.send(Err(error));
                    return;
                }
            };
            if uncertain && let Some(slot) = permit {
                slot.forget();
            }
        })?;
    ready.recv().map_err(|_| Error::OwnershipUncertain)?
}

/// Starts a supervisor with fixed explicit environment and no shell.
pub fn launch(ctx: &Context, spec: Spec) -> Result<Process> {
    spawn(ctx, spec, false)
}
/// The bounded path retains its admission on an uncertain start or exit.
pub fn launch_supervisor_bound(ctx: &Context, spec: Spec) -> Result<Process> {
    spawn(ctx, spec, true)
}
