//! Single private relay per retained EC2 machine. A target is a lookup key,
//! never a caller-selected path or authority to bypass the provider's checks.
mod channel;
#[cfg(test)]
mod tests;

use super::LEASE;
use crate::{
    qga::Context,
    session::{self, Driver},
};
use anyhow::{Context as _, Result, bail, ensure};
use channel::{Channel, Closure};
use std::{
    sync::{Arc, Mutex, OnceLock},
    time::Duration,
};
use tokio::{
    io::{AsyncRead, AsyncWrite, AsyncWriteExt},
    sync::watch,
    time::Instant,
};

const PENDING: &str = "guest attachment is sealed or requires reconciliation";
const NOTICE: Duration = Duration::from_secs(1);

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Target {
    pub region: String,
    pub stack_id: String,
    pub instance_id: String,
}

/// The provider returns the same retained allocation until permanent removal.
/// resource_closed is cancelled on physical owner revocation.
pub struct Entry {
    pub target: Target,
    pub canonical: String,
    pub session_socket: String,
    pub uuid: String,
    pub image_sha256: String,
    pub lifetime: Context,
    pub resource_closed: Context,
    pub shell: bool,
}

pub type Dial<S> = (Option<S>, Option<anyhow::Error>);
pub trait Provider: Send + Sync + 'static {
    type Stream: AsyncRead + AsyncWrite + Unpin + Send + 'static;
    fn configured(&self) -> bool;
    fn retained(&self, region: &str, instance: &str) -> Option<Arc<Entry>>;
    /// Synchronous actor fence, including exact retained identity, readiness,
    /// lifetime, not sealed, and not shutting down. No SQL or blocking I/O.
    fn current(&self, entry: &Arc<Entry>) -> bool;
    /// Check the matching region/stack/instance, ready state and exact plan
    /// in storage. Release the transaction before returning.
    fn ready(&self, ctx: &Context, entry: &Entry) -> bool;
    /// Use only the prepared session endpoint. Observe cancellation, and
    /// return any acquired stream even alongside an error.
    fn dial(&self, ctx: &Context, entry: &Entry)
    -> impl Future<Output = Dial<Self::Stream>> + Send;
}

/// Exactly one owner per runtime. Share its slot between all consumers.
pub struct Slot<P: Provider>(OnceLock<Arc<Backend<P>>>);
impl<P: Provider> Default for Slot<P> {
    fn default() -> Self {
        Self(OnceLock::new())
    }
}
impl<P: Provider> Slot<P> {
    pub fn get(&self, provider: Arc<P>, image_sha256: String) -> Result<Arc<Backend<P>>> {
        ensure!(provider.configured(), LEASE);
        let backend = self.0.get_or_init(|| {
            Arc::new(Backend {
                provider: provider.clone(),
                image_sha256: image_sha256.clone(),
                state: Mutex::default(),
            })
        });
        ensure!(
            provider.configured()
                && Arc::ptr_eq(&provider, &backend.provider)
                && backend.image_sha256 == image_sha256,
            LEASE
        );
        Ok(backend.clone())
    }
    pub fn existing(&self) -> Option<Arc<Backend<P>>> {
        self.0.get().cloned()
    }
}

pub struct Backend<P: Provider> {
    provider: Arc<P>,
    image_sha256: String,
    state: Mutex<State>,
}
#[derive(Default)]
struct State {
    closed: bool,
    // A replacement must first join the previous attempt. The active map
    // and cleanup history therefore always contain exactly the same entries.
    attempts: Vec<Arc<Attempt>>,
}
impl State {
    fn find(&self, e: &Arc<Entry>) -> Option<&Arc<Attempt>> {
        self.attempts.iter().find(|a| Arc::ptr_eq(e, &a.entry))
    }
}
struct Attempt {
    entry: Arc<Entry>,
    done: watch::Sender<Option<Arc<Report>>>,
}
#[derive(Default)]
struct Report {
    connection: Option<Arc<Closure>>,
    driver: Option<Arc<Driver>>,
}

impl Attempt {
    async fn report(&self, ctx: &Context) -> Result<Arc<Report>> {
        let mut rx = self.done.subscribe();
        tokio::select! {
            v=rx.wait_for(Option::is_some)=>v?.clone().context(PENDING),
            _=ctx.cancelled()=>{ctx.check()?;bail!(PENDING)}
        }
    }
    async fn joined(&self, ctx: &Context, forget: bool) -> Result<()> {
        let report = self.report(ctx).await?;
        let Some(conn) = &report.connection else {
            ensure!(forget, PENDING);
            return Ok(());
        };
        let closed = conn.wait(ctx).await;
        let complete = match &report.driver {
            Some(driver) => driver.wait_cleanup(ctx).await,
            None => Ok(()),
        };
        if let (Err(a), Err(b)) = (&closed, &complete) {
            bail!("{a}\n{b}");
        }
        closed?;
        complete?;
        Ok(())
    }
    async fn join(&self, ctx: &Context) -> Result<()> {
        let report = self.done.borrow().clone().context(PENDING)?;
        let Some(conn) = &report.connection else {
            return Ok(());
        };
        let closed = conn.closed_at().context(PENDING)?;
        if let Some(driver) = &report.driver {
            ensure!(driver.wait_cleanup(ctx).await.is_ok(), PENDING);
            if driver.exit_acknowledged() {
                return Ok(());
            }
        }
        tokio::select! {
            _=tokio::time::sleep_until(closed+NOTICE)=>Ok(()),
            _=ctx.cancelled()=>{ctx.check()?;bail!(PENDING)}
        }
    }
}
struct Cancel(Option<Context>);
impl Drop for Cancel {
    fn drop(&mut self) {
        if let Some(ctx) = &self.0 {
            ctx.cancel();
        }
    }
}

impl<P: Provider> Backend<P> {
    fn target(&self, ctx: &Context, region: &str, id: &str) -> Result<Arc<Entry>> {
        ensure!(!ctx.is_cancelled(), LEASE);
        let e = self.provider.retained(region, id).context(PENDING)?;
        ensure!(
            e.target.region == region
                && e.target.instance_id == id
                && self.provider.current(&e)
                && !e.session_socket.is_empty()
                && e.image_sha256 == self.image_sha256
                && self.provider.ready(ctx, &e)
                && self.provider.current(&e),
            PENDING
        );
        Ok(e)
    }
    pub fn resolve(&self, ctx: &Context, region: &str, id: &str) -> Result<Target> {
        let e = self.target(ctx, region, id)?;
        ensure!(!e.shell, PENDING);
        Ok(e.target.clone())
    }
    fn check(&self, ctx: &Context, e: &Arc<Entry>) -> Result<()> {
        ensure!(
            self.target(ctx, &e.target.region, &e.target.instance_id)
                .is_ok_and(|entry| Arc::ptr_eq(&entry, e)),
            PENDING
        );
        Ok(())
    }
    pub async fn open(self: &Arc<Self>, ctx: &Context, target: &Target) -> Result<Arc<Driver>> {
        let e = self
            .target(ctx, &target.region, &target.instance_id)
            .map_err(|_| anyhow::anyhow!(PENDING))?;
        ensure!(&e.target == target, PENDING);
        let deadline = ctx.deadline().context(LEASE)?;
        ensure!(deadline > Instant::now(), LEASE);
        let owned = ctx.child(deadline.min(e.lifetime.deadline().context(LEASE)?));
        let runtime = tokio::runtime::Handle::try_current().context(LEASE)?;
        let mut cancel = Cancel(Some(owned.clone()));
        let owner = e.lifetime.clone();
        let watch = owned.clone();
        runtime.spawn(async move {
            tokio::select! {_=owner.cancelled()=>watch.cancel(),_=watch.cancelled()=>{}}
        });
        let prior = self.state.lock().unwrap().find(&e).cloned();
        if let Some(p) = &prior {
            p.join(&owned).await?;
        }
        let attempt = {
            let mut state = self.state.lock().unwrap();
            let same = match (state.find(&e), &prior) {
                (None, None) => true,
                (Some(a), Some(b)) => Arc::ptr_eq(a, b),
                _ => false,
            };
            ensure!(
                !state.closed
                    && same
                    && self.provider.current(&e)
                    && state.attempts.len() < 8192
                    && (prior.is_some() || state.attempts.len() < 1024),
                PENDING
            );
            state.attempts.retain(|a| !Arc::ptr_eq(&a.entry, &e));
            let a = Arc::new(Attempt {
                entry: e,
                done: watch::channel(None).0,
            });
            state.attempts.push(a.clone());
            a
        };
        // A dropped caller cancels the request, never the retained worker.
        // Shutdown snapshots the attempt before it can acquire a stream.
        let backend = self.clone();
        let result = runtime
            .spawn(async move {
                let mut report = Report::default();
                let result = backend.connect(&owned, &attempt.entry, &mut report).await;
                attempt.done.send_replace(Some(Arc::new(report)));
                result
            })
            .await??;
        cancel.0 = None;
        Ok(result)
    }
    async fn connect(
        &self,
        ctx: &Context,
        e: &Arc<Entry>,
        report: &mut Report,
    ) -> Result<Arc<Driver>> {
        self.check(ctx, e)?;
        let (stream, error) = self.provider.dial(ctx, e).await;
        let Some(stream) = stream else {
            if let Some(err) = error {
                return Err(err);
            }
            bail!("private session dial returned no channel");
        };
        let mut conn = Channel::new(stream, self.provider.clone(), e.clone(), ctx.clone());
        report.connection = Some(conn.closed.clone());
        if let Some(error) = error {
            let _ = conn.shutdown().await;
            return Err(error);
        }
        let resource = e.resource_closed.clone();
        let watch = ctx.clone();
        tokio::spawn(async move {
            tokio::select! {_=resource.cancelled()=>watch.cancel(),_=watch.cancelled()=>{}}
        });
        let driver = match conn.handshake(ctx, &e.uuid).await {
            Ok(d) => Arc::new(d),
            Err(err) => {
                if let Some(d) = err.driver {
                    let driver = Arc::<Driver>::from(d);
                    report.driver = Some(driver.clone());
                    let _ = driver.close().await;
                }
                return Err(err.error.into());
            }
        };
        report.driver = Some(driver.clone());
        if let Err(err) = self.check(ctx, e) {
            let _ = driver.close().await;
            return Err(err);
        }
        Ok(driver)
    }
    /// Call only after permanently sealing/removing the corresponding VM.
    pub async fn forget(&self, ctx: &Context, e: &Arc<Entry>) -> Result<()> {
        let prior = self.state.lock().unwrap().find(e).cloned();
        if let Some(a) = prior {
            a.joined(ctx, true).await?;
            self.state
                .lock()
                .unwrap()
                .attempts
                .retain(|v| !Arc::ptr_eq(v, &a));
        }
        Ok(())
    }
    pub async fn wait_cleanup(&self, ctx: &Context) -> Result<()> {
        let attempts = {
            let mut state = self.state.lock().unwrap();
            state.closed = true;
            state.attempts.clone()
        };
        let mut failures = Vec::new();
        for a in attempts {
            if let Err(e) = a.joined(ctx, false).await {
                failures.push(e.to_string());
            }
        }
        ensure!(failures.is_empty(), "{}", failures.join("\n"));
        Ok(())
    }
}
