//! One connection that we open to a service of the guest. Its source port is
//! not used again before the guest has forgotten it.
use super::{super::attachment::Exchange, *};
use crate::net::{routes::TcpRoute, sessions::TcpProbeSession};

/// The connection opens with `dial`, so nothing leaves before its admission.
pub struct Probe<R: Resource> {
    nic: Arc<Nic<R>>,
    route: TcpRoute,
    stage: watch::Sender<Stage>,
    held: Arc<Held>,
}
#[derive(Clone, Copy, PartialEq, Eq)]
enum Stage {
    Waiting,
    Open(tcp::Id),
    /// No frame of it can follow.
    Gone,
}
/// What a connection needs until its last frame.
struct Held {
    tuple: TcpProbeSession,
    admitted: Mutex<Option<Arc<Admitted>>>,
}
impl Held {
    fn end(&self) {
        drop(self.admitted.lock().unwrap().take());
        self.tuple.revoke();
    }
}
impl<R: Resource> Probe<R> {
    pub(super) fn new(nic: Arc<Nic<R>>, tuple: TcpProbeSession) -> Self {
        Self {
            nic,
            route: tuple.route(),
            stage: watch::channel(Stage::Waiting).0,
            held: Arc::new(Held {
                tuple,
                admitted: Mutex::default(),
            }),
        }
    }
    pub(super) fn hold(&self, admitted: Arc<Admitted>) {
        *self.held.admitted.lock().unwrap() = Some(admitted);
    }
    fn release(&self) {
        self.stage.send_if_modified(|stage| match *stage {
            Stage::Waiting => {
                self.held.end();
                *stage = Stage::Gone;
                true
            }
            Stage::Open(id) => {
                self.nic.stack().release(id);
                self.nic.wake.notify_one();
                false
            }
            Stage::Gone => false,
        });
    }
    /// Once, and not after `release`.
    fn begin(&self) -> Result<tcp::Id> {
        let mut begun = Err(Error::Closed);
        self.stage.send_if_modified(|stage| {
            if *stage != Stage::Waiting {
                return false;
            }
            let expires = self.nic.now() + MAX_PROBE_SESSION_LIFETIME;
            begun = self
                .nic
                .stack()
                .dial(self.route, expires)
                .map_err(stack_error);
            let Ok(id) = begun else {
                return false;
            };
            *stage = Stage::Open(id);
            true
        });
        let id = begun?;
        self.nic.wake.notify_one();
        let (nic, held, stage) = (self.nic.clone(), self.held.clone(), self.stage.clone());
        tokio::spawn(async move {
            poll_fn(|cx| nic.stack().gone(id, cx.waker())).await;
            held.end();
            stage.send_replace(Stage::Gone);
        });
        Ok(id)
    }
    async fn connect(&self, ctx: &Context) -> Result<Stream<R>> {
        let id = self.begin()?;
        let connected = poll_fn(|cx| self.nic.stack().connected(id, cx.waker()));
        tokio::select! {
            biased;
            _ = ctx.cancelled() => Err(check(ctx).err().unwrap_or(Error::Cancelled)),
            result = connected => {
                result.map_err(stack_error)?;
                Ok(Stream::new(self.nic.clone(), id))
            }
        }
    }
    async fn gone(&self) {
        let mut stage = self.stage.subscribe();
        // The sender lives in self.
        let _ = stage.wait_for(|s| *s == Stage::Gone).await;
    }
    async fn finish(&self) -> Result<()> {
        self.release();
        tokio::time::timeout(CLOSE_TIMEOUT, self.gone())
            .await
            .map_err(|_| Error::DrainPending)
    }
}
impl<R: Resource> Drop for Probe<R> {
    fn drop(&mut self) {
        self.release();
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
        self.gone().await;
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
