//! Bounded, side-effect-free guest-sync-delimited initialization. The trusted
//! lifecycle owner supplies the fixed private path and all transport operations.
//! No guest command or guest command handle is part of the retry loop.
use super::{Context, Error, Result};
use std::{
    io,
    sync::{Arc, OnceLock},
    time::Duration,
};
use tokio::time::Instant;

pub const STARTUP_BUDGET: Duration = Duration::from_secs(120);
pub const MAX_HANDSHAKES: usize = 60;
pub const MAX_BUSY_DIALS: usize = 1200;

/// Only macOS maps a full listener queue to this refusal during guest boot.
/// Linux treats the same condition as a missing listener.
pub fn listener_busy(error: &Error) -> bool {
    cfg!(target_os = "macos")
        && matches!(error,Error::Io(e) if e.kind()==io::ErrorKind::ConnectionRefused)
}

pub trait Close: Send + Sync {
    fn close(&self) -> Result<()>;
}

#[derive(Debug)]
struct Shared<T> {
    raw: T,
    receipt: OnceLock<std::result::Result<(), Arc<Error>>>,
}

/// Both handshake cleanup and the readiness loop use the same close receipt.
#[derive(Debug)]
pub struct Tracked<T>(Arc<Shared<T>>);
impl<T> Clone for Tracked<T> {
    fn clone(&self) -> Self {
        Self(self.0.clone())
    }
}
impl<T: Close> Tracked<T> {
    fn new(raw: T) -> Self {
        Self(Arc::new(Shared {
            raw,
            receipt: OnceLock::new(),
        }))
    }
    /// Access for handshake I/O. Always close through the wrapper.
    pub fn transport(&self) -> &T {
        &self.0.raw
    }
    pub fn close(&self) -> std::result::Result<(), Arc<Error>> {
        self.0
            .receipt
            .get_or_init(|| self.0.raw.close().map_err(Arc::new))
            .clone()
    }
}

/// An operation may fail after acquiring a resource. Never discard the
/// handle just because the other half of the result contains an error.
pub type Attempt<T> = (Option<T>, Option<Error>);

/// Operations observe the supplied context and may not renew its deadline.
/// Handshake also enforces the existing QGA per-RPC timeout.
pub trait Ops: Send {
    type Transport: Close + 'static;
    type Client: Send;
    fn dial(
        &mut self,
        ctx: &Context,
        path: &str,
    ) -> impl Future<Output = Attempt<Self::Transport>> + Send;
    fn handshake(
        &mut self,
        ctx: &Context,
        transport: Tracked<Self::Transport>,
    ) -> impl Future<Output = Attempt<Self::Client>> + Send;
    fn pause(&mut self, ctx: &Context) -> impl Future<Output = Result<()>> + Send;
    fn busy(&self, _: &Error) -> bool {
        false
    }
}

#[derive(Debug)]
pub enum Failure<T, C> {
    Lease(Option<Error>),
    Dial {
        transport: Option<T>,
        error: Error,
    },
    Pending {
        client: C,
        error: Error,
    },
    UncertainClose {
        transport: Tracked<T>,
        error: Option<Error>,
        close: Arc<Error>,
    },
    Error(Error),
}

// While the handshake future is suspended, a dropped caller cannot receive a
// partial handle. Close this attempt unless ownership has passed to a client.
struct InFlight<'a, T: Close>(&'a Tracked<T>, bool);
impl<T: Close> Drop for InFlight<'_, T> {
    fn drop(&mut self) {
        if self.1 {
            let _ = self.0.close();
        }
    }
}

struct Startup(Context);
impl Drop for Startup {
    fn drop(&mut self) {
        self.0.cancel();
    }
}

fn timeout(error: &Error) -> bool {
    matches!(error, Error::Deadline)
        || matches!(error,Error::Io(e) if matches!(e.kind(),io::ErrorKind::TimedOut|io::ErrorKind::WouldBlock))
}

async fn dial<O: Ops>(
    ctx: &Context,
    path: &str,
    ops: &mut O,
    busy: &mut usize,
) -> std::result::Result<O::Transport, Failure<O::Transport, O::Client>> {
    loop {
        ctx.check().map_err(Failure::Error)?;
        match ops.dial(ctx, path).await {
            (Some(raw), None) => return Ok(raw),
            (None, None) => return Err(Failure::Lease(None)),
            (None, Some(error)) if ops.busy(&error) && *busy < MAX_BUSY_DIALS => {
                *busy += 1;
                ops.pause(ctx).await.map_err(Failure::Error)?;
            }
            (transport, Some(error)) => return Err(Failure::Dial { transport, error }),
        }
    }
}

pub async fn await_canonical<O: Ops>(
    parent: Option<&Context>,
    path: &str,
    ops: &mut O,
) -> std::result::Result<O::Client, Failure<O::Transport, O::Client>> {
    let parent = parent.ok_or(Failure::Lease(None))?;
    let startup = Startup(parent.child(Instant::now() + STARTUP_BUDGET));
    let ctx = &startup.0;
    let mut busy = 0;
    for attempt in 1..=MAX_HANDSHAKES {
        let transport = Tracked::new(dial(ctx, path, ops, &mut busy).await?);
        let attempt_result = {
            let mut pending = InFlight(&transport, true);
            let result = ops.handshake(ctx, transport.clone()).await;
            pending.1 = false;
            result
        };
        let error = match attempt_result {
            (Some(client), None) => return Ok(client),
            (Some(client), Some(error)) => return Err(Failure::Pending { client, error }),
            (None, error) => error,
        };
        if let Err(close) = transport.close() {
            return Err(Failure::UncertainClose {
                transport,
                error,
                close,
            });
        }
        ctx.check().map_err(Failure::Error)?;
        if !error.as_ref().is_some_and(timeout) {
            return Err(Failure::Lease(error));
        }
        if attempt < MAX_HANDSHAKES {
            ops.pause(ctx).await.map_err(Failure::Error)?;
        }
    }
    Err(Failure::Error(Error::Deadline))
}

#[cfg(test)]
mod tests;
