//! Native uptime and private bootstrap for the trusted launcher. A descriptor
//! type check cannot establish launcher ownership or anonymity. Never pass
//! participant-selected endpoints or publish the bootstrap as HTTP data.
use super::{Clock, ERR_CLOCK, MAX_TICKS};
use anyhow::{Result, ensure};
use nix::time::ClockId;
use rustix::{fs::FileType, io::FdFlags};
use std::{
    io::{self, Read},
    os::fd::{AsRawFd, OwnedFd},
    time::{Duration, Instant},
};

#[cfg(test)]
mod tests;

#[cfg(target_os = "linux")]
const SOURCE: ClockId = ClockId::CLOCK_MONOTONIC;
#[cfg(target_os = "linux")]
const KIND: &str = super::LINUX_MONOTONIC;
// Darwin CLOCK_MONOTONIC includes sleep. CLOCK_UPTIME_RAW uses the same
// clock basis as mach_absolute_time and excludes sleep.
#[cfg(target_os = "macos")]
const SOURCE: ClockId = ClockId::from_raw(libc::CLOCK_UPTIME_RAW);
#[cfg(target_os = "macos")]
const KIND: &str = super::DARWIN_UPTIME_RAW;

fn ticks(seconds: i64, nanos: i64, elapsed: Duration) -> Result<i64> {
    ensure!(
        elapsed <= Duration::from_millis(1)
            && (0..=MAX_TICKS / 1000).contains(&seconds)
            && (0..1_000_000_000).contains(&nanos),
        ERR_CLOCK
    );
    Ok(seconds * 1000 + nanos / 1_000_000)
}

/// Couple the OS sample to an Instant within a bounded sampling interval.
/// Entropy is supplied by the trusted process owner.
#[allow(
    clippy::disallowed_methods,
    reason = "native monotonic anchor brackets exactly one platform clock sample"
)]
pub fn new(entropy: impl Read) -> Result<Clock> {
    let anchor = Instant::now();
    let ts = SOURCE.now()?;
    let millis = ticks(ts.tv_sec(), ts.tv_nsec(), anchor.elapsed())?;
    Clock::new_platform(anchor, millis, entropy, KIND)
}

fn take<T: AsRawFd>(slot: &mut Option<T>, number: i32) -> Result<T> {
    ensure!(
        slot.as_ref().is_some_and(|fd| fd.as_raw_fd() == number),
        ERR_CLOCK
    );
    slot.take().ok_or_else(|| anyhow::anyhow!(ERR_CLOCK))
}

/// The launcher supplies exactly FD3. Once accepted, it is consumed even
/// on error and never used again after an uncertain close.
pub fn bootstrap_inherited(slot: &mut Option<OwnedFd>, entropy: impl Read) -> Result<Clock> {
    send(take(slot, 3)?, || new(entropy))
}

/// Only Linux qualifies executable FD4. In particular, Darwin support for
/// the clock never authorizes a Battle launch or touches this descriptor.
pub fn close_inherited_executable(slot: &mut Option<OwnedFd>) -> Result<()> {
    close_executable(slot)
}

fn close_executable(slot: &mut Option<impl Endpoint + AsRawFd>) -> Result<()> {
    ensure!(cfg!(target_os = "linux"), ERR_CLOCK);
    take(slot, 4)?.close()
}

trait Endpoint: Sized {
    fn flags(&self) -> Result<FdFlags>;
    fn set_flags(&mut self, flags: FdFlags) -> Result<()>;
    fn kind(&self) -> Result<FileType>;
    fn emit(&mut self, raw: &[u8]) -> Result<()>;
    fn close(self) -> Result<()>;
}

impl Endpoint for OwnedFd {
    fn flags(&self) -> Result<FdFlags> {
        Ok(rustix::io::fcntl_getfd(self)?)
    }
    fn set_flags(&mut self, flags: FdFlags) -> Result<()> {
        Ok(rustix::io::fcntl_setfd(self, flags)?)
    }
    fn kind(&self) -> Result<FileType> {
        Ok(FileType::from_raw_mode(rustix::fs::fstat(self)?.st_mode))
    }
    fn emit(&mut self, mut raw: &[u8]) -> Result<()> {
        while !raw.is_empty() {
            let n = rustix::io::retry_on_intr(|| rustix::io::write(&*self, raw))?;
            if n == 0 {
                return Err(io::Error::from(io::ErrorKind::WriteZero).into());
            }
            raw = &raw[n..];
        }
        Ok(())
    }
    fn close(self) -> Result<()> {
        Ok(nix::unistd::close(self)?)
    }
}

fn send(mut fd: impl Endpoint, clock: impl FnOnce() -> Result<Clock>) -> Result<Clock> {
    let result = (|| -> Result<Clock> {
        fd.set_flags(fd.flags()? | FdFlags::CLOEXEC)?;
        ensure!(fd.flags()?.contains(FdFlags::CLOEXEC), ERR_CLOCK);
        ensure!(
            matches!(fd.kind()?, FileType::Fifo | FileType::Socket),
            ERR_CLOCK
        );
        let clock = clock()?;
        let mut data = serde_json::to_vec(&clock.bootstrap())?;
        data.push(b'\n');
        fd.emit(&data)?;
        Ok(clock)
    })();
    match (result, fd.close()) {
        (Ok(clock), Ok(())) => Ok(clock),
        (Err(e), Ok(())) | (Ok(_), Err(e)) => Err(e),
        (Err(e), Err(close)) => {
            Err(e.context(format!("closing private clock descriptor: {close}")))
        }
    }
}
