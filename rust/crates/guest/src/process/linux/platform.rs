//! Linux native adapter. Stable Rust lacks CommandExt::create_pidfd. Have
//! the child open its own pidfd before exec, then transfer the handle over
//! a private socket pair. No PID lookup of another process or PID signaling.
#![allow(
    unsafe_code,
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "native child setup is confined to the pre-exec hook"
)]
use super::*;
use rustix::net::{
    self, RecvAncillaryBuffer, RecvAncillaryMessage, RecvFlags, SendAncillaryBuffer,
    SendAncillaryMessage, SendFlags,
};
use rustix::process::{PidfdFlags, getpid, getppid, pidfd_open, set_parent_process_death_signal};
use std::{
    io::{IoSlice, IoSliceMut},
    mem::MaybeUninit,
    os::unix::{net::UnixStream, process::CommandExt},
    process::{Command, Stdio},
};

fn send_identity(channel: &UnixStream) -> io::Result<()> {
    let fd = pidfd_open(getpid(), PidfdFlags::empty())?;
    let mut space = [MaybeUninit::uninit(); rustix::cmsg_space!(ScmRights(1))];
    let fds = [fd.as_fd()];
    let mut data = SendAncillaryBuffer::new(&mut space);
    if !data.push(SendAncillaryMessage::ScmRights(&fds))
        || net::sendmsg(
            channel,
            &[IoSlice::new(b"P")],
            &mut data,
            SendFlags::NOSIGNAL,
        )? != 1
    {
        return Err(io::Error::from_raw_os_error(libc::EIO));
    }
    Ok(())
}
fn receive_identity(channel: &UnixStream) -> Result<OwnedFd> {
    let mut space = [MaybeUninit::uninit(); rustix::cmsg_space!(ScmRights(1))];
    let mut data = RecvAncillaryBuffer::new(&mut space);
    let mut marker = [0];
    let result = rustix::io::retry_on_intr(|| {
        net::recvmsg(
            channel,
            &mut [IoSliceMut::new(&mut marker)],
            &mut data,
            RecvFlags::CMSG_CLOEXEC,
        )
    })?;
    if result.bytes != 1 || marker != *b"P" {
        return Err(Error::OwnershipUncertain);
    }
    let mut messages = data.drain();
    if let Some(RecvAncillaryMessage::ScmRights(mut rights)) = messages.next()
        && let Some(fd) = rights.next()
    {
        return Ok(fd);
    }
    Err(Error::OwnershipUncertain)
}

pub(super) fn start(
    ctx: &Context,
    spec: Spec,
    bound: bool,
    private: Option<&OwnedFd>,
) -> Result<(Child, OwnedFd)> {
    let probe = pidfd_open(getpid(), PidfdFlags::empty())?;
    if !matches!(
        waitid(
            WaitId::PidFd(probe.as_fd()),
            WaitIdOptions::EXITED | WaitIdOptions::NOHANG
        ),
        Err(Errno::CHILD)
    ) {
        return Err(Error::Unsupported);
    }
    let mut cmd = Command::new(&spec.executable);
    cmd.args(spec.args)
        .env_clear()
        .current_dir("/")
        .process_group(0)
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null());
    for entry in &spec.env {
        let (name, value) = entry.split_once('=').ok_or(Error::Invalid)?;
        cmd.env(name, value);
    }
    let parent = getpid();
    let (rx, tx) = UnixStream::pair()?;
    let peer = rx.as_raw_fd();
    let slot = private.map(AsRawFd::as_raw_fd);
    // SAFETY: the hook uses only syscall wrappers, stack buffers, and
    // descriptors retained by this command. No allocation, locks or logging.
    unsafe {
        cmd.pre_exec(move || {
            if bound {
                set_parent_process_death_signal(Some(Signal::KILL))?;
                if getppid() != Some(parent) {
                    return Err(io::Error::from_raw_os_error(libc::ECHILD));
                }
            }
            // Only the parent may hold the receiving end. Require its
            // explicit acknowledgement before the child can exec. In
            // particular a full parent fd table cannot lose a live child.
            if libc::close(peer) != 0 {
                return Err(io::Error::last_os_error());
            }
            send_identity(&tx)?;
            let mut accepted = [0];
            if rustix::io::retry_on_intr(|| rustix::io::read(&tx, &mut accepted[..]))? != 1
                || accepted != *b"A"
            {
                return Err(io::Error::from_raw_os_error(libc::EIO));
            }
            // Mark inherited descriptors close-on-exec without disturbing
            // std's exec-error pipe. Only the optional private slot survives.
            if libc::syscall(
                libc::SYS_close_range,
                3u32,
                u32::MAX,
                libc::CLOSE_RANGE_CLOEXEC,
            ) != 0
            {
                mark_inherited()?;
            }
            if let Some(from) = slot {
                let rc = if from == PRIVATE_FD {
                    libc::fcntl(from, libc::F_SETFD, 0)
                } else {
                    libc::dup2(from, PRIVATE_FD)
                };
                if rc < 0 {
                    return Err(io::Error::last_os_error());
                }
            }
            Ok(())
        });
    }
    check(ctx)?;
    let receiver = std::thread::Builder::new()
        .name("guest-pidfd".into())
        .spawn(move || -> Result<OwnedFd> {
            let result = (|| {
                let fd = receive_identity(&rx)?;
                if rustix::io::retry_on_intr(|| net::send(&rx, b"A", SendFlags::NOSIGNAL))? != 1 {
                    return Err(Error::OwnershipUncertain);
                }
                Ok(fd)
            })();
            if result.is_err() {
                let _ = rx.shutdown(std::net::Shutdown::Both);
            }
            result
        })?;
    let child = cmd.spawn();
    // Release our copy of tx so the receiver also observes EOF when the
    // child setup failed before sending its descriptor.
    drop(cmd);
    let receipt = receiver.join();
    let mut child = child?;
    match receipt {
        Ok(Ok(fd)) => Ok((child, fd)),
        _ => {
            // An aborted hook or an unexpected receiver panic provides
            // no usable signal handle. Remain the sole reaper.
            let _ = child.wait();
            Err(Error::OwnershipUncertain)
        }
    }
}

// Linux 5.4 supports pidfd waits but predates CLOSE_RANGE_CLOEXEC.
// Walk this fork's descriptor table with a fixed buffer, without allocation.
fn mark_inherited() -> io::Result<()> {
    use rustix::fs::{Mode, OFlags, RawDir, open};
    let dir = open(
        c"/proc/self/fd",
        OFlags::RDONLY | OFlags::DIRECTORY | OFlags::CLOEXEC,
        Mode::empty(),
    )?;
    let mut buf = [MaybeUninit::uninit(); 4096];
    let mut entries = RawDir::new(dir, &mut buf);
    while let Some(entry) = entries.next() {
        let entry = entry?;
        let name = entry.file_name().to_bytes();
        if matches!(name, b"." | b"..") {
            continue;
        }
        let Some(fd) = std::str::from_utf8(name)
            .ok()
            .and_then(|s| s.parse::<i32>().ok())
        else {
            return Err(io::Error::from_raw_os_error(libc::EIO));
        };
        // SAFETY: the single-threaded child owns this copy of the fd table.
        if fd >= 3 && unsafe { libc::fcntl(fd, libc::F_SETFD, libc::FD_CLOEXEC) } < 0 {
            return Err(io::Error::last_os_error());
        }
    }
    Ok(())
}
