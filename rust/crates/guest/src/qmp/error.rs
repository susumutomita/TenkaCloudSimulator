use std::{fmt, io};

pub type Result<T> = std::result::Result<T, Error>;

#[derive(Debug)]
pub enum Error {
    Closed,
    Protocol,
    Limit,
    Identity,
    NotPaused,
    Options,
    Deadline,
    Cancelled,
    Io(io::Error),
    /// A correlated command rejection. Treat the strings as untrusted.
    Remote {
        class: String,
        description: String,
    },
    /// Never retry, reconnect or release a lease based on this error.
    ControlUncertain {
        command: &'static str,
        source: Box<Error>,
    },
}

impl From<io::Error> for Error {
    fn from(e: io::Error) -> Self {
        Self::Io(e)
    }
}

impl From<io::ErrorKind> for Error {
    fn from(kind: io::ErrorKind) -> Self {
        Self::Io(kind.into())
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
            Self::ControlUncertain { source, .. } => Some(source.as_ref()),
            Self::Io(e) => Some(e),
            _ => None,
        }
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Closed => f.write_str("QMP client is closed"),
            Self::Protocol => f.write_str("invalid QMP response"),
            Self::Limit => f.write_str("QMP response limit exceeded"),
            Self::Identity => f.write_str("QMP VM identity mismatch"),
            Self::NotPaused => f.write_str("QMP did not confirm paused VM"),
            Self::Options => f.write_str("invalid QMP timeout or expected UUID"),
            Self::Deadline => f.write_str("context deadline exceeded"),
            Self::Cancelled => f.write_str("context canceled"),
            Self::Io(e) => e.fmt(f),
            Self::Remote { class, description } => {
                write!(f, "QMP rejected request: {class}: {description}")
            }
            Self::ControlUncertain { command, source } => {
                write!(f, "QMP {command} outcome uncertain: {source}")
            }
        }
    }
}
