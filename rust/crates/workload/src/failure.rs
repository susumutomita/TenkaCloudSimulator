//! How work for a container fails, and how it ends before its time.
use tokio::sync::watch;

/// A failure with a documented status code, or any other one. A build phase
/// reports the second kind as CLIENT_ERROR.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Failure {
    code: Option<&'static str>,
    pub message: String,
}

pub type Result<T, E = Failure> = std::result::Result<T, E>;

impl Failure {
    pub fn client(message: impl Into<String>) -> Self {
        Self::coded("CLIENT_ERROR", message)
    }
    pub fn denied(message: impl Into<String>) -> Self {
        Self::coded("ACCESS_DENIED", message)
    }
    pub fn coded(code: &'static str, message: impl Into<String>) -> Self {
        Self {
            code: Some(code),
            message: message.into(),
        }
    }
    pub fn code(&self) -> &'static str {
        self.code.unwrap_or("CLIENT_ERROR")
    }
}

impl From<String> for Failure {
    fn from(message: String) -> Self {
        Self {
            code: None,
            message,
        }
    }
}

impl From<&str> for Failure {
    fn from(message: &str) -> Self {
        message.to_owned().into()
    }
}

impl std::fmt::Display for Failure {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        if let Some(code) = self.code {
            write!(f, "{code}: ")?;
        }
        f.write_str(&self.message)
    }
}

impl std::error::Error for Failure {}

/// Why work ends before its time.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Cause {
    Timeout,
    Stopped,
    Shutdown,
}

/// The end of some work. The first cause stays.
#[derive(Debug, Default)]
pub struct Halt(watch::Sender<Option<Cause>>);

impl Halt {
    pub fn end(&self, cause: Cause) {
        self.0.send_if_modified(|known| {
            let first = known.is_none();
            if first {
                *known = Some(cause);
            }
            first
        });
    }

    pub fn cause(&self) -> Option<Cause> {
        *self.0.borrow()
    }

    pub async fn ended(&self) -> Cause {
        let mut known = self.0.subscribe();
        // The sender lives as long as this borrow of it.
        let cause = known.wait_for(Option::is_some).await;
        cause.ok().and_then(|c| *c).unwrap_or(Cause::Shutdown)
    }

    /// Work until the end. Dropped work also drops its requests and processes.
    pub async fn limit<T>(&self, work: impl Future<Output = Result<T>>) -> Result<T> {
        tokio::select! {
            biased;
            cause = self.ended() => Err(match cause {
                Cause::Timeout => "the build timed out",
                Cause::Stopped => "the build was stopped",
                Cause::Shutdown => "the simulator stops",
            }.into()),
            done = work => done,
        }
    }
}
