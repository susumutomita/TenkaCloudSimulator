//! Initial descriptor adoption, before the supervisor creates any handles.
//! The caller must enter this mode first in main and terminate on return.
#![allow(
    unsafe_code,
    reason = "Rust has no safe constructor for inherited descriptors at process entry"
)]
use super::{CONTROL, PRIVATE_FD};
use nix::libc;
use std::{
    io,
    os::{
        fd::{FromRawFd, OwnedFd},
        unix::net::UnixStream,
    },
};

pub(in crate::process::darwin) fn endpoints() -> io::Result<(UnixStream, OwnedFd)> {
    // SAFETY: F_GETFD only checks these integer slots. No pointer argument
    // is required. No descriptor can be reused in this single-threaded path.
    if unsafe { libc::fcntl(CONTROL, libc::F_GETFD) } < 0
        || unsafe { libc::fcntl(PRIVATE_FD, libc::F_GETFD) } < 0
    {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: These distinct inherited descriptors were just checked and
    // are adopted exactly once, before any application initialization.
    let (socket, private) = unsafe {
        (
            OwnedFd::from_raw_fd(CONTROL),
            OwnedFd::from_raw_fd(PRIVATE_FD),
        )
    };
    let meta = rustix::fs::fstat(&socket)?;
    if rustix::fs::FileType::from_raw_mode(meta.st_mode) != rustix::fs::FileType::Socket {
        return Err(io::Error::other("invalid supervisor endpoint"));
    }
    Ok((socket.into(), private))
}

pub(in crate::process::darwin) fn anonymous_pipe(fd: &OwnedFd) -> io::Result<bool> {
    use std::os::fd::AsRawFd;
    // F_GETPATH accepts a PATH_MAX-byte output. We only inspect the syscall
    // result. Named FIFO paths may contain non-Unicode bytes, so do not
    // decode them. XNU refuses anonymous (non-vnode) pipes with EBADF.
    let mut buf = [0u8; libc::PATH_MAX as usize];
    // SAFETY: the borrowed descriptor is live and the complete fixed-size
    // output remains writable for the duration of fcntl.
    if unsafe { libc::fcntl(fd.as_raw_fd(), libc::F_GETPATH, buf.as_mut_ptr()) } >= 0 {
        return Ok(false);
    }
    let error = io::Error::last_os_error();
    if error.raw_os_error() == Some(libc::EBADF) {
        Ok(true)
    } else {
        Err(error)
    }
}
