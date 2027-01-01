//! One pinned creator thread owns the launch and the kernel wait. The
//! caller may abandon observation without losing the reaper.
#![allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "native Linux child supervision requires a dedicated creator thread"
)]
use super::*;
use rustix::{
    io::Errno,
    process::{Signal, WaitId, WaitIdOptions, pidfd_send_signal, waitid},
};
use std::{
    os::fd::{AsFd, AsRawFd, OwnedFd},
    process::Child,
};
mod platform;

#[derive(Clone)]
pub struct Process {
    fd: Arc<Mutex<Option<Arc<OwnedFd>>>>,
    done: watch::Receiver<Option<Result<Exit>>>,
}
impl Process {
    pub async fn wait(&self, ctx: &Context) -> Result<Exit> {
        observe(ctx, self.done.clone()).await
    }
    pub(super) fn terminate(&self) -> Result<()> {
        let lock = self.fd.lock().map_err(|_| Error::OwnershipUncertain)?;
        if let Some(fd) = lock.as_ref() {
            match pidfd_send_signal(fd, Signal::KILL) {
                Ok(()) | Err(Errno::SRCH) => (),
                Err(e) => return Err(e.into()),
            }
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
    fd: Arc<Mutex<Option<Arc<OwnedFd>>>>,
    waiter: Arc<OwnedFd>,
    child: Child,
    done: watch::Sender<Option<Result<Exit>>>,
}
impl Owner {
    pub(super) fn reap(mut self) -> Result<Exit> {
        let result = self.wait();
        if result.is_ok()
            && let Ok(mut handle) = self.fd.lock()
        {
            handle.take();
        }
        self.done.send_replace(Some(result.clone()));
        result
    }
    fn wait(&mut self) -> Result<Exit> {
        rustix::io::retry_on_intr(|| {
            waitid(
                WaitId::PidFd(self.waiter.as_fd()),
                WaitIdOptions::EXITED | WaitIdOptions::NOWAIT,
            )
        })?
        .ok_or(Error::OwnershipUncertain)?;
        let status = self.child.wait()?;
        Ok(Exit {
            reaped: true,
            code: status.code().unwrap_or(-1),
        })
    }
}
pub(super) fn start(
    ctx: &Context,
    spec: Spec,
    bound: bool,
    private: Option<OwnedFd>,
) -> Result<(Process, Owner, bool)> {
    let launch = check(ctx).and_then(|_| platform::start(ctx, spec, bound, private.as_ref()));
    let released = private.is_none_or(|fd| nix::unistd::close(fd).is_ok());
    if launch.is_err() && !released {
        return Err(Error::OwnershipUncertain);
    }
    let (child, fd) = launch?;
    let waiter = Arc::new(fd);
    let (sender, done) = watch::channel(None);
    let fd = Arc::new(Mutex::new(Some(waiter.clone())));
    let process = Process {
        fd: fd.clone(),
        done,
    };
    Ok((
        process,
        Owner {
            fd,
            waiter,
            child,
            done: sender,
        },
        released,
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
        .name("guest-owner".into())
        .spawn(move || {
            let _permit = permit;
            match start(&ctx, spec, bound, None) {
                Ok((process, owner, _)) => {
                    if let Err(lost) = sender.send(Ok(process))
                        && let Ok(handle) = lost.0
                    {
                        let _ = handle.terminate();
                    }
                    let _ = owner.reap();
                }
                Err(e) => {
                    let _ = sender.send(Err(e));
                }
            }
        })?;
    ready.recv().map_err(|_| Error::OwnershipUncertain)?
}
pub fn launch(ctx: &Context, spec: Spec) -> Result<Process> {
    spawn(ctx, spec, false)
}
pub fn launch_supervisor_bound(ctx: &Context, spec: Spec) -> Result<Process> {
    spawn(ctx, spec, true)
}

#[cfg(test)]
pub(super) mod tests;
