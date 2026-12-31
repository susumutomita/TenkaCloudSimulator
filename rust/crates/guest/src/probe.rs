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
    WithCleanup {
        operation: &'static str,
        cleanup: &'static str,
    },
}

impl std::error::Error for Error {}
impl Error {
    fn message(self) -> &'static str {
        match self {
            Self::WithCleanup { operation, .. } => operation,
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
        }
    }
    pub fn contains(self, cause: Self) -> bool {
        self == cause
            || matches!(self, Self::WithCleanup { operation, cleanup }
            if operation == cause.message() || cleanup == cause.message())
    }
}
impl std::fmt::Display for Error {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::WithCleanup { operation, cleanup } => write!(f, "{operation}\n{cleanup}"),
            _ => f.write_str(self.message()),
        }
    }
}

// Both single-use and persistent transports must finish teardown before
// publishing an observation. Neither failure may hide the other.
fn after_cleanup<T, U>(received: Result<T>, closed: Result<U>) -> Result<(T, U)> {
    match (received, closed) {
        (Ok(value), Ok(status)) => Ok((value, status)),
        (Err(error), Ok(_)) | (Ok(_), Err(error)) => Err(error),
        (Err(operation), Err(cleanup)) => Err(Error::WithCleanup {
            operation: operation.message(),
            cleanup: cleanup.message(),
        }),
    }
}

pub type Result<T> = std::result::Result<T, Error>;

#[cfg(test)]
static SLOT_TEST: tokio::sync::Mutex<()> = tokio::sync::Mutex::const_new(());
