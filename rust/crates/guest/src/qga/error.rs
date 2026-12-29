use std::{fmt, io};

pub type Result<T> = std::result::Result<T, Error>;

#[derive(Debug)]
pub enum Error {
    Closed,
    InvalidCommand,
    InvalidHandle,
    Capacity,
    Limit(&'static str),
    Protocol,
    OutputTruncated,
    Options,
    Deadline,
    Cancelled,
    Io(io::Error),
    /// A correlated rejection. Both strings are untrusted guest data.
    Remote {
        class: String,
        description: String,
    },
    /// The command may be running. Never retry it automatically.
    StartUncertain(Box<Error>),
}

impl From<io::Error> for Error {
    fn from(e: io::Error) -> Self {
        Self::Io(e)
    }
}

impl From<serde_json::Error> for Error {
    fn from(_: serde_json::Error) -> Self {
        Self::Protocol
    }
}

impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::StartUncertain(source) => Some(source.as_ref()),
            Self::Io(e) => Some(e),
            _ => None,
        }
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Closed => f.write_str("guest control client is closed"),
            Self::InvalidCommand => f.write_str("invalid guest command"),
            Self::InvalidHandle => f.write_str("invalid or retired guest command handle"),
            Self::Capacity => f.write_str("guest command handle capacity reached"),
            Self::Limit(detail) => write!(f, "guest control byte limit exceeded: {detail}"),
            Self::Protocol => f.write_str("invalid guest control response"),
            Self::OutputTruncated => f.write_str("guest command output was truncated"),
            Self::Options => {
                f.write_str("guest control RPC timeout must be positive and at most five seconds")
            }
            Self::Deadline => f.write_str("context deadline exceeded"),
            Self::Cancelled => f.write_str("context canceled"),
            Self::Io(e) => e.fmt(f),
            Self::Remote { class, description } => {
                write!(f, "guest agent rejected request: {class}: {description}")
            }
            Self::StartUncertain(source) => write!(f, "guest command may have started: {source}"),
        }
    }
}
