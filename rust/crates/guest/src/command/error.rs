use super::qga;
use std::fmt;

#[derive(Debug)]
pub enum Error {
    Closed,
    Busy,
    InvalidHandle,
    InvalidTimeout,
    PollTooSoon,
    PollLimit,
    CleanupRequired(Option<Box<Error>>),
    Client(qga::Error),
}
impl Error {
    pub(super) fn cleanup(cause: Option<Self>) -> Self {
        Self::CleanupRequired(cause.map(Box::new))
    }
}
impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::CleanupRequired(Some(err)) => Some(err.as_ref()),
            Self::Client(err) => Some(err),
            _ => None,
        }
    }
}
impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Closed => f.write_str("guest command driver is closed or quarantined"),
            Self::Busy => f.write_str("guest command driver already has an active operation"),
            Self::InvalidHandle => f.write_str("guest command handle belongs to another driver"),
            Self::InvalidTimeout => {
                f.write_str("guest command timeout must be positive and at most one hour")
            }
            Self::PollTooSoon => f.write_str("guest command status polling is rate limited"),
            Self::PollLimit => f.write_str("guest command status poll budget exhausted"),
            Self::Client(e) => e.fmt(f),
            Self::CleanupRequired(cause) => {
                f.write_str("guest command outcome is uncertain; lifecycle cleanup is required")?;
                if let Some(e) = cause {
                    write!(f, ": {e}")?;
                }
                Ok(())
            }
        }
    }
}
