//! The supervisor is the sole waiter for its child. No asynchronous path
//! ever signals a PID after waitpid, including during direct termination.
use super::{
    platform,
    protocol::{self, CONTROL, PROTOCOL_ERROR, START_FAILED},
    wait_code,
};
use nix::{
    errno::Errno,
    sys::{
        event::{EvFlags, EventFilter, FilterFlag, KEvent, Kqueue},
        signal::{SigSet, Signal, kill},
    },
    unistd::Pid,
};
use std::{env, ffi::OsString, io::Write, path::Path, process};

/// Call first in main, before creating threads, descriptors or a runtime.
/// A normal invocation returns. Supervisor mode consumes its inherited
/// endpoints and exits without initializing the simulator.
pub fn run_supervisor_if_requested() {
    let mut args = env::args_os().skip(1);
    if !args.next().is_some_and(|arg| arg == protocol::ARG) {
        return;
    }
    let (Some(mode), Some(exe)) = (args.next(), args.next()) else {
        return;
    };
    process::exit(supervise(mode, Path::new(&exe), args.collect()));
}

fn supervise(mode: OsString, exe: &Path, args: Vec<OsString>) -> i32 {
    let Ok((mut socket, slot)) = platform::endpoints() else {
        return PROTOCOL_ERROR;
    };
    let private = if mode == "fd3" {
        Some(slot)
    } else if mode == "none" {
        if nix::unistd::close(slot).is_err() {
            return PROTOCOL_ERROR;
        }
        None
    } else {
        return PROTOCOL_ERROR;
    };
    if !exe.is_absolute() {
        return PROTOCOL_ERROR;
    }
    let Ok(queue) = notifications() else {
        return PROTOCOL_ERROR;
    };
    let Ok((child, released)) = platform::spawn_child(exe, &args, private) else {
        let _ = socket.write_all(&[protocol::FAILURE]);
        return START_FAILED;
    };
    if !released || socket.write_all(&[protocol::START]).is_err() || !exited(&queue, child) {
        // The child remains unreaped. Only this process can reap it, so the
        // numeric identifier cannot be reused before this kill request.
        let _ = kill(child, Signal::SIGKILL);
    }
    let Ok(code) = wait_code(child) else {
        return PROTOCOL_ERROR;
    };
    let _ = socket.write_all(&protocol::receipt(code));
    0
}

fn event(id: usize, filter: EventFilter, notes: FilterFlag) -> KEvent {
    KEvent::new(
        id,
        filter,
        EvFlags::EV_ADD | EvFlags::EV_ONESHOT,
        notes,
        0,
        0,
    )
}
fn notifications() -> nix::Result<Kqueue> {
    let queue = Kqueue::new()?;
    // Consume termination signals through the same event queue as owner
    // loss. spawn_child explicitly clears its signal mask.
    let mut signals = SigSet::empty();
    for signal in [Signal::SIGTERM, Signal::SIGINT, Signal::SIGHUP] {
        signals.add(signal);
        queue.kevent(
            &[event(
                signal as usize,
                EventFilter::EVFILT_SIGNAL,
                FilterFlag::empty(),
            )],
            &mut [],
            None,
        )?;
    }
    signals.thread_block()?;
    queue.kevent(
        &[event(
            CONTROL as usize,
            EventFilter::EVFILT_READ,
            FilterFlag::empty(),
        )],
        &mut [],
        None,
    )?;
    Ok(queue)
}

// Any control input (including EOF), signal or queue error means kill.
// ESRCH is the race in which the child exited before registration.
fn exited(queue: &Kqueue, child: Pid) -> bool {
    let change = event(
        child.as_raw() as usize,
        EventFilter::EVFILT_PROC,
        FilterFlag::NOTE_EXIT,
    );
    if let Err(err) = queue.kevent(&[change], &mut [], None) {
        return err == Errno::ESRCH;
    }
    let mut result = [change];
    loop {
        match queue.kevent(&[], &mut result, None) {
            Err(Errno::EINTR) => continue,
            Ok(1) => {
                return result[0].filter() == Ok(EventFilter::EVFILT_PROC)
                    && !result[0].flags().contains(EvFlags::EV_ERROR);
            }
            _ => return false,
        }
    }
}
