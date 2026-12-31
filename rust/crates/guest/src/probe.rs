//! In-process HTTP observation capability. Commands carry no network
//! coordinates; only the trusted scope selects the retained operation.
pub mod attachment;
pub mod command;
pub mod exchange;
pub mod header;
pub mod observer;
pub mod operation;
pub mod outcome;
pub mod owned;
pub mod passive;
pub mod scope;
pub mod wire;

use std::time::{Duration, Instant};

pub type Key = [u8; 16];
pub const OBSERVATION_TIMEOUT: Duration = Duration::from_secs(8);
pub const MAX_WIRE_MILLIS: i64 = crate::probeclock::MAX_TICKS;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Deadline {
    Epoch(i64),
    Monotonic(Instant),
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Error {
    Config,
    Binding,
    Deadline,
    Cancelled,
    Closed,
    Limit,
    Capacity,
    DrainPending,
    DrainUncertain,
    OwnedSession,
    SessionCapacity,
    HttpResponse,
    Io,
}

impl std::error::Error for Error {}
impl std::fmt::Display for Error {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(match self {
            Self::Config => "invalid private TCP binding",
            Self::Binding => "HTTP probe operation key already binds a different target",
            Self::Deadline => "context deadline exceeded",
            Self::Cancelled => "context canceled",
            Self::Closed => "private TCP engine closed",
            Self::Limit => "private TCP exchange budget exhausted",
            Self::Capacity => "private TCP capacity exhausted",
            Self::DrainPending => "private transport drain pending",
            Self::DrainUncertain => "private transport stream closure unconfirmed",
            Self::OwnedSession => "owned probe session unavailable or authority uncertain",
            Self::SessionCapacity => "private TCP session capacity exhausted",
            Self::HttpResponse => "unsupported private HTTP response",
            Self::Io => "private TCP stream failure",
        })
    }
}

pub type Result<T> = std::result::Result<T, Error>;

#[cfg(test)]
static SLOT_TEST: tokio::sync::Mutex<()> = tokio::sync::Mutex::const_new(());
