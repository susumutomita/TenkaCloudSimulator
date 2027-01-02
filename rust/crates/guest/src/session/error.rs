use super::{Context, Driver};
use std::{fmt, io, sync::Arc};

pub type Result<T> = std::result::Result<T, Error>;

#[derive(Debug, Clone)]
pub enum Error {
    Protocol,
    Closed,
    Lifetime,
    Deadline,
    Cancelled,
    Unavailable,
    Io(Arc<io::Error>),
    CloseUnconfirmed(Box<Error>),
}

impl From<io::Error> for Error {
    fn from(e: io::Error) -> Self {
        Self::Io(Arc::new(e))
    }
}

impl From<io::ErrorKind> for Error {
    fn from(e: io::ErrorKind) -> Self {
        io::Error::from(e).into()
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Protocol => f.write_str("invalid guest session frame"),
            Self::Closed => f.write_str("guest session closed"),
            Self::Lifetime => f.write_str("bounded guest session lifetime required"),
            Self::Deadline => f.write_str("context deadline exceeded"),
            Self::Cancelled => f.write_str("context canceled"),
            Self::Unavailable => f.write_str("guest session unavailable"),
            Self::Io(e) => e.fmt(f),
            Self::CloseUnconfirmed(e) => write!(f, "transport close unconfirmed: {e}"),
        }
    }
}

impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Io(e) => Some(e.as_ref()),
            Self::CloseUnconfirmed(e) => Some(e.as_ref()),
            _ => None,
        }
    }
}

/// After taking ownership, even a failed handshake carries a cleanup receipt.
pub struct InitError {
    pub error: Error,
    pub driver: Option<Box<Driver>>,
}

impl fmt::Debug for InitError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("InitError")
            .field("error", &self.error)
            .field("owns_transport", &self.driver.is_some())
            .finish()
    }
}
impl fmt::Display for InitError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        self.error.fmt(f)
    }
}
impl std::error::Error for InitError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        Some(&self.error)
    }
}

pub(super) fn check(ctx: &Context) -> Result<()> {
    ctx.check().map_err(|e| match e {
        crate::qga::Error::Deadline => Error::Deadline,
        _ => Error::Cancelled,
    })
}

pub(super) async fn interrupted(ctx: &Context) -> Error {
    ctx.cancelled().await;
    check(ctx).err().unwrap_or(Error::Cancelled)
}
