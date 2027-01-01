//! Asks the kernel of macOS. The emulator and its supervisor run as the user of
//! this program, and the kernel shows the arguments of no other user.
#![allow(
    unsafe_code,
    reason = "libproc and sysctl have no safe interface in this workspace"
)]
use super::{HIDDEN, Processes};
use anyhow::{Result, ensure};
use std::{io::Error, mem::size_of, ptr::null_mut};

/// `PROC_UID_ONLY` of `sys/proc_info.h`.
const BY_USER: u32 = 4;

pub(super) struct System;

impl Processes for System {
    fn list(&self) -> Result<Vec<u32>> {
        let mut pids = vec![0_u32; 1024];
        loop {
            let size = i32::try_from(pids.len() * size_of::<u32>())?;
            // SAFETY: the buffer is writable for `size` bytes, and any bytes are a u32.
            let used = unsafe {
                libc::proc_listpids(BY_USER, libc::geteuid(), pids.as_mut_ptr().cast(), size)
            };
            ensure!(used > 0, Error::last_os_error());
            if used < size {
                pids.truncate(usize::try_from(used)? / size_of::<u32>());
                return Ok(pids);
            }
            pids.resize(pids.len() * 2, 0); // There may be more.
        }
    }

    fn arguments(&self, pid: u32) -> Result<Vec<u8>> {
        let mut name = [libc::CTL_KERN, libc::KERN_PROCARGS2, i32::try_from(pid)?];
        let mut ask = |buffer: *mut u8, size: &mut usize| {
            // SAFETY: the buffer is writable for `size` bytes, or null to ask for its size.
            let code =
                unsafe { libc::sysctl(name.as_mut_ptr(), 3, buffer.cast(), size, null_mut(), 0) };
            if code == 0 {
                Ok(())
            } else {
                Err(Error::last_os_error())
            }
        };
        let mut size = 0;
        ask(null_mut(), &mut size)?;
        let mut arguments = vec![0; size];
        ask(arguments.as_mut_ptr(), &mut size)?;
        arguments.truncate(size);
        // They follow their number, of four bytes.
        ensure!(arguments.len() > 4, HIDDEN);
        Ok(arguments)
    }

    /// Also a process that ended and that its parent has not asked about yet.
    fn ended(&self, pid: u32) -> bool {
        const SIZE: i32 = size_of::<libc::proc_bsdinfo>() as i32;
        let Ok(pid) = i32::try_from(pid) else {
            return false;
        };
        let mut info = std::mem::MaybeUninit::<libc::proc_bsdinfo>::uninit();
        // SAFETY: the buffer is writable for `SIZE` bytes. It is not read.
        let used = unsafe {
            libc::proc_pidinfo(
                pid,
                libc::PROC_PIDTBSDINFO,
                0,
                info.as_mut_ptr().cast(),
                SIZE,
            )
        };
        used <= 0 && Error::last_os_error().raw_os_error() == Some(libc::ESRCH)
    }
}
