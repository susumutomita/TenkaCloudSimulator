//! Native spawn actions. Stage all sources above the destination slots so
//! sparse or rearranged parent descriptors cannot change the mapping.
#![allow(
    clippy::disallowed_types,
    reason = "native launch owns explicit /dev/null handles"
)]
use super::{
    Context, Error, PRIVATE_FD, Result, Spec, check,
    protocol::{ARG, CONTROL},
};
use nix::{
    libc,
    spawn::{PosixSpawnAttr, PosixSpawnFileActions, PosixSpawnFlags as Flags, posix_spawn},
    sys::signal::{SigSet, Signal},
    unistd::Pid,
};
use rustix::io::fcntl_dupfd_cloexec;
use std::{
    env,
    ffi::{CString, OsStr},
    fs::OpenOptions,
    io,
    os::{
        fd::{AsFd, AsRawFd, OwnedFd},
        unix::{ffi::OsStrExt, net::UnixStream},
    },
    path::Path,
};
mod inherited;
pub(super) use inherited::{anonymous_pipe, endpoints};

fn cstring(s: &OsStr) -> io::Result<CString> {
    CString::new(s.as_bytes()).map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e))
}
fn stage(fd: impl AsFd) -> io::Result<OwnedFd> {
    Ok(fcntl_dupfd_cloexec(fd, CONTROL + 1)?)
}

pub(super) fn spawn_supervisor(
    ctx: &Context,
    spec: Spec,
    private: Option<&OwnedFd>,
) -> Result<(Pid, UnixStream, bool)> {
    let this = env::current_exe()?;
    if !this.is_absolute() {
        return Err(Error::Invalid);
    }
    let mode = if private.is_some() { "fd3" } else { "none" };
    let mut argv = vec![
        cstring(this.as_os_str())?,
        cstring(OsStr::new(ARG))?,
        cstring(OsStr::new(mode))?,
        cstring(spec.executable.as_os_str())?,
    ];
    for arg in spec.args {
        argv.push(cstring(OsStr::new(&arg))?);
    }
    let env = spec
        .env
        .into_iter()
        .map(|s| cstring(OsStr::new(&s)))
        .collect::<io::Result<Vec<_>>>()?;
    let (owner, control) = UnixStream::pair()?;
    let socket = stage(&control)?;
    nix::unistd::close(control).map_err(io::Error::from)?;
    let null = stage(
        OpenOptions::new()
            .read(true)
            .write(true)
            .open("/dev/null")?,
    )?;
    check(ctx)?;
    let slot = private.map(stage).transpose()?;
    let pid = spawn(
        &this,
        &argv,
        &env,
        &null,
        Some(slot.as_ref().unwrap_or(&null)),
        Some(&socket),
    )
    .map_err(io::Error::from);
    let released = slot.is_none_or(|fd| nix::unistd::close(fd).is_ok());
    let closed = nix::unistd::close(socket).is_ok();
    if pid.is_err() && !released {
        return Err(Error::OwnershipUncertain);
    }
    Ok((pid?, owner, closed && released))
}

pub(super) fn spawn_child(
    exe: &Path,
    args: &[std::ffi::OsString],
    private: Option<OwnedFd>,
) -> io::Result<(Pid, bool)> {
    env::set_current_dir("/")?;
    let mut argv = vec![cstring(exe.as_os_str())?];
    for arg in args {
        argv.push(cstring(arg)?);
    }
    let env = env::vars_os()
        .map(|(mut k, v)| {
            k.push("=");
            k.push(v);
            cstring(&k)
        })
        .collect::<io::Result<Vec<_>>>()?;
    let null = stage(
        OpenOptions::new()
            .read(true)
            .write(true)
            .open("/dev/null")?,
    )?;
    let slot = private.as_ref().map(stage).transpose()?;
    if let Some(fd) = private {
        nix::unistd::close(fd)?;
    }
    let child = spawn(exe, &argv, &env, &null, slot.as_ref(), None);
    let released = slot.is_none_or(|fd| nix::unistd::close(fd).is_ok());
    Ok((child?, released))
}

fn spawn(
    exe: &Path,
    argv: &[CString],
    env: &[CString],
    null: &OwnedFd,
    slot: Option<&OwnedFd>,
    control: Option<&OwnedFd>,
) -> nix::Result<Pid> {
    let mut actions = PosixSpawnFileActions::init()?;
    for fd in 0..3 {
        actions.add_dup2(null.as_raw_fd(), fd)?;
    }
    if let Some(fd) = slot {
        actions.add_dup2(fd.as_raw_fd(), PRIVATE_FD)?;
    }
    let mut attrs = PosixSpawnAttr::init()?;
    // Darwin defaults all other descriptors closed, including the owner
    // endpoint, event queue, and any private descriptors of sibling guests.
    let mut flags = Flags::from_bits_retain(libc::POSIX_SPAWN_CLOEXEC_DEFAULT)
        | Flags::POSIX_SPAWN_SETSIGMASK
        | Flags::POSIX_SPAWN_SETSIGDEF;
    let mut defaults = SigSet::empty();
    for sig in [
        Signal::SIGINT,
        Signal::SIGHUP,
        Signal::SIGTERM,
        Signal::SIGCHLD,
        Signal::SIGPIPE,
    ] {
        defaults.add(sig);
    }
    attrs.set_sigdefault(&defaults)?;
    attrs.set_sigmask(&SigSet::empty())?;
    if let Some(socket) = control {
        actions.add_dup2(socket.as_raw_fd(), CONTROL)?;
        attrs.set_pgroup(Pid::from_raw(0))?;
        flags |= Flags::POSIX_SPAWN_SETPGROUP;
    }
    attrs.set_flags(flags)?;
    posix_spawn(exe, &actions, &attrs, argv, env)
}
