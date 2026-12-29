use super::{Error, Result};
use std::sync::Arc;
use tokio::sync::watch;
use tokio::time::Instant;

/// One cancellation scope. Cancelling a child leaves the parent usable.
#[derive(Clone)]
pub struct Context {
    deadline: Option<Instant>,
    signal: watch::Sender<bool>,
    parent: Option<Arc<Context>>,
}

impl Default for Context {
    fn default() -> Self {
        Self {
            deadline: None,
            signal: watch::channel(false).0,
            parent: None,
        }
    }
}

impl Context {
    pub fn until(deadline: Instant) -> Self {
        Self {
            deadline: Some(deadline),
            ..Self::default()
        }
    }

    pub(crate) fn scoped(&self) -> Self {
        Self {
            parent: Some(Arc::new(self.clone())),
            deadline: self.deadline,
            ..Self::default()
        }
    }
    pub fn child(&self, deadline: Instant) -> Self {
        Self {
            parent: Some(Arc::new(self.clone())),
            ..Self::until(self.deadline.map_or(deadline, |limit| limit.min(deadline)))
        }
    }

    pub fn deadline(&self) -> Option<Instant> {
        self.deadline
    }

    pub fn cancel(&self) {
        self.signal.send_replace(true);
    }

    pub fn is_cancelled(&self) -> bool {
        self.check().is_err()
    }

    pub fn check(&self) -> Result<()> {
        let mut current = Some(self);
        while let Some(ctx) = current {
            if *ctx.signal.borrow() {
                return Err(Error::Cancelled);
            }
            current = ctx.parent.as_deref();
        }
        if self.deadline.is_some_and(|d| Instant::now() >= d) {
            return Err(Error::Deadline);
        }
        Ok(())
    }

    pub async fn cancelled(&self) {
        let mut rx = self.signal.subscribe();
        tokio::select! {
            _ = rx.wait_for(|v| *v) => {},
            _ = async {
                if let Some(parent) = &self.parent {
                    Box::pin(parent.cancelled()).await;
                } else {
                    std::future::pending::<()>().await;
                }
            } => {},
            _ = async {
                if let Some(deadline) = self.deadline {
                    tokio::time::sleep_until(deadline).await;
                } else {
                    std::future::pending::<()>().await;
                }
            } => {},
        }
    }
}
