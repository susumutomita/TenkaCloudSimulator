use super::{Attachment, Context, Error, Failure, Instant, Permit, Persistent, Resource, Result};
use crate::{net::sessions::MAX_PROBE_SESSION_LIFETIME, probe::observer::check};
use std::{sync::Arc, time::Duration};
use tokio::time::{sleep, sleep_until};

pub const DIAL_LIFETIME: Duration =
    MAX_PROBE_SESSION_LIFETIME.saturating_sub(Duration::from_secs(2));
pub type Opened<'a> = Box<dyn FnOnce(u16) -> Result<Permit> + Send + 'a>;

/// Close is idempotent. begin_close stops new output and starts an orderly
/// drain. done signals only after the last possible frame of this exchange.
pub trait Exchange: Send + Sync + 'static {
    type Stream: Send;
    fn local_port(&self) -> u16;
    fn begin_close(&self);
    fn close(&self) -> impl Future<Output = Result<()>> + Send;
    fn done(&self) -> impl Future<Output = ()> + Send;
    fn dial(&self, ctx: &Context) -> impl Future<Output = Result<Self::Stream>> + Send;
}

// Dropping an in-flight call must close just this exchange, never the NIC.
struct Pending<'a, E: Exchange>(Option<&'a E>);
impl<E: Exchange> Drop for Pending<'_, E> {
    fn drop(&mut self) {
        if let Some(exchange) = self.0 {
            exchange.begin_close();
        }
    }
}
async fn release<E: Exchange>(exchange: Arc<E>, expiry: Instant, closed: Permit) {
    tokio::select! {
        _=exchange.done()=>{},
        _=sleep_until(expiry)=>{
            exchange.begin_close();
            exchange.done().await;
        }
    }
    closed();
}

impl<R: Resource, T: Persistent> Attachment<R, T> {
    /// The caller closes the resulting stream. A request cancellation can
    /// stop a pending dial but cannot revoke the session midway through a
    /// frame, or shorten a successfully handed-off connection's lifetime.
    pub async fn dial(
        &self,
        ctx: &Context,
        port: u16,
        opened: Option<Opened<'_>>,
    ) -> std::result::Result<<T::Probe as Exchange>::Stream, Failure> {
        let transport = self.transport.as_ref().ok_or(Error::OwnedSession)?;
        // Ensure both the retry loop and the post-admission release worker
        // have a runtime before opening an exchange or accepting a permit.
        let runtime = tokio::runtime::Handle::try_current().map_err(|_| Error::OwnedSession)?;
        let lifetime = transport.lifetime();
        let exchange = loop {
            match transport.open(lifetime, port) {
                Err(e @ (Error::Capacity | Error::SessionCapacity)) => tokio::select! {
                    biased;
                    _=ctx.cancelled()=>return Err(Failure::join(e,check(ctx).err())),
                    _=sleep(Duration::from_millis(20))=>{},
                },
                other => break other?,
            }
        };
        let mut pending = Pending(Some(exchange.as_ref()));
        let client = exchange.local_port();
        let admitted = match opened {
            Some(f) => f(client),
            None => self.owner.admit_exchange(ctx, client, port),
        };
        let closed = match admitted {
            Ok(closed) => closed,
            Err(e) => return Err(Failure::join(e, exchange.close().await.err())),
        };
        runtime.spawn(release(
            exchange.clone(),
            Instant::now() + DIAL_LIFETIME,
            closed,
        ));
        let dial = exchange.dial(lifetime);
        tokio::pin!(dial);
        let result = tokio::select! {
            r=&mut dial=>r,
            _=ctx.cancelled()=>{
                exchange.begin_close();
                dial.await
            }
        };
        match result {
            Ok(stream) => {
                pending.0 = None;
                Ok(stream)
            }
            Err(e) => {
                let interrupted = check(ctx).err();
                Err(Failure::join(
                    e,
                    interrupted.into_iter().chain(exchange.close().await.err()),
                ))
            }
        }
    }
}
