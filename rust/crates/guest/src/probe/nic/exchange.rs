//! One connection that we open to a service of the guest. Its source port is
//! not used again before the guest has forgotten it.
use super::{super::attachment::Exchange, *};
use crate::net::{routes::TcpRoute, sessions::TcpProbeSession};

pub struct Probe<R: Resource> {
    nic: Arc<Nic<R>>,
    id: tcp::Id,
    route: TcpRoute,
}
impl<R: Resource> Probe<R> {
    pub(super) fn new(nic: Arc<Nic<R>>, id: tcp::Id, tuple: TcpProbeSession) -> Self {
        let (card, route) = (nic.clone(), tuple.route());
        tokio::spawn(async move {
            card.gone(id).await;
            tuple.revoke();
        });
        Self { nic, id, route }
    }
    fn release(&self) {
        self.nic.stack().release(self.id);
        self.nic.wake.notify_one();
    }
    async fn connect(&self, ctx: &Context) -> Result<Stream<R>> {
        let connected = poll_fn(|cx| self.nic.stack().connected(self.id, cx.waker()));
        tokio::select! {
            biased;
            _ = ctx.cancelled() => Err(check(ctx).err().unwrap_or(Error::Cancelled)),
            result = connected => {
                result.map_err(stack_error)?;
                Ok(Stream::new(self.nic.clone(), self.id))
            }
        }
    }
    async fn finish(&self) -> Result<()> {
        self.release();
        tokio::time::timeout(CLOSE_TIMEOUT, self.nic.gone(self.id))
            .await
            .map_err(|_| Error::DrainPending)
    }
}
impl<R: Resource> Nic<R> {
    async fn gone(&self, id: tcp::Id) {
        poll_fn(|cx| self.stack().gone(id, cx.waker())).await;
    }
}

impl<R: Resource> Exchange for Probe<R> {
    type Stream = Stream<R>;
    fn local_port(&self) -> u16 {
        self.route.local_port
    }
    fn begin_close(&self) {
        self.release();
    }
    async fn close(&self) -> Result<()> {
        self.finish().await
    }
    async fn done(&self) {
        self.nic.gone(self.id).await;
    }
    async fn dial(&self, ctx: &Context) -> Result<Stream<R>> {
        self.connect(ctx).await
    }
}

impl<R: Resource> observer::Child for Probe<R> {
    type Stream = Stream<R>;
    fn route(&self) -> TcpRoute {
        self.route
    }
    fn admission(&self) -> Result<()> {
        check(&self.nic.lifetime)
    }
    async fn dial(&self, ctx: &Context) -> Result<Stream<R>> {
        self.connect(ctx).await
    }
    async fn drain(self, _: &Context) -> Result<()> {
        self.finish().await
    }
}
