//! Native supervisor of one trusted, non-daemonizing host child. No path,
//! argument or environment entry is derived from participant input.
use crate::qga::Context;
use std::{
    collections::HashSet,
    fmt, io,
    path::PathBuf,
    sync::{Arc, Mutex},
};
use tokio::sync::{Semaphore, watch};

#[cfg(target_os = "linux")]
mod linux;
#[cfg(target_os = "linux")]
pub use linux::{Process, launch, launch_supervisor_bound};

pub const MAX_SUPERVISOR_BOUND: usize = 16;
pub const PRIVATE_FD: i32 = 3;
static SLOTS: Semaphore = Semaphore::const_new(MAX_SUPERVISOR_BOUND);

#[derive(Clone, Debug)]
pub struct Spec {
    pub executable: PathBuf,
    pub args: Vec<String>,
    /// Explicit, even when empty. No inherited environment.
    pub env: Vec<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Exit {
    pub reaped: bool,
    pub code: i32,
}
#[derive(Debug, Clone)]
pub enum Error {
    OwnershipUncertain,
    SupervisorBudget,
    Unsupported,
    Invalid,
    Cancelled,
    Deadline,
    Io(Arc<io::Error>),
}
impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            Self::OwnershipUncertain => "guestprocess: child ownership uncertain",
            Self::SupervisorBudget => "guestprocess: supervisor-bound launch budget exhausted",
            Self::Unsupported => "guestprocess: operation unsupported",
            Self::Invalid => "guestprocess: invalid trusted launch specification",
            Self::Cancelled => "context canceled",
            Self::Deadline => "context deadline exceeded",
            Self::Io(e) => return e.fmt(f),
        })
    }
}
impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Io(e) => Some(e.as_ref()),
            _ => None,
        }
    }
}
impl From<io::Error> for Error {
    fn from(e: io::Error) -> Self {
        Self::Io(Arc::new(e))
    }
}
impl From<rustix::io::Errno> for Error {
    fn from(e: rustix::io::Errno) -> Self {
        io::Error::from(e).into()
    }
}
pub type Result<T> = std::result::Result<T, Error>;
fn check(ctx: &Context) -> Result<()> {
    ctx.check().map_err(|e| match e {
        crate::qga::Error::Deadline => Error::Deadline,
        _ => Error::Cancelled,
    })
}
impl Spec {
    pub fn validate(&self) -> Result<()> {
        if !self.executable.is_absolute()
            || self.executable.as_os_str().as_encoded_bytes().contains(&0)
            || self.args.iter().any(|s| s.contains('\0'))
        {
            return Err(Error::Invalid);
        }
        let mut seen = HashSet::new();
        for entry in &self.env {
            let (key, _) = entry.split_once('=').ok_or(Error::Invalid)?;
            if key.is_empty() || !seen.insert(key) || entry.contains('\0') {
                return Err(Error::Invalid);
            }
        }
        Ok(())
    }
}

async fn observe<T: Clone>(ctx: &Context, mut rx: watch::Receiver<Option<Result<T>>>) -> Result<T> {
    check(ctx)?;
    tokio::select! {
        biased;
        _=ctx.cancelled()=>{check(ctx)?; Err(Error::Cancelled)},
        value=rx.wait_for(Option::is_some)=>value.map_err(|_|Error::OwnershipUncertain)?.clone().ok_or(Error::OwnershipUncertain)?,
    }
}

#[cfg(target_os = "macos")]
mod darwin;
#[cfg(target_os = "macos")]
pub use darwin::{Process, launch, launch_supervisor_bound, run_supervisor_if_requested};
pub mod attempt;

pub mod nic;
pub use nic::{NicLaunch, begin_nic_launch};
