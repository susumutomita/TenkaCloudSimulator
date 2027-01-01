//! A private socket pair and the attempt inheriting the peer at FD 3.
//! The trusted owner supplies fixed invocation data. No external connection,
//! caller-selected descriptor or PID is supported. Reaping an exact child is
//! distinct from VM containment and from closing the local endpoint.
use super::{
    Error, Exit, Result, Spec,
    attempt::{self, LaunchAttempt},
    check,
};
use crate::qga::Context;
use std::{
    fmt, io,
    os::fd::OwnedFd,
    pin::Pin,
    sync::{Arc, LazyLock, Mutex, OnceLock},
    task::{Context as Task, Poll, Waker},
};
use tokio::{
    io::{AsyncRead, AsyncWrite, ReadBuf},
    net::UnixStream,
    sync::watch,
};

#[cfg(test)]
mod tests;

const LIMIT: usize = 8;
type Registry = Arc<Mutex<Vec<Arc<Owner>>>>;
static OWNERS: LazyLock<Registry> = LazyLock::new(Registry::default);

// The test boundary replaces only the attempt. Every stream remains a private
// pair, and tests never cross the native launch boundary.
type Observation<'a> = Pin<Box<dyn Future<Output = Result<()>> + Send + 'a>>;
trait Attempt: Send + Sync {
    fn cancel(&self) -> Result<()>;
    fn ready<'a>(&'a self, ctx: &'a Context) -> Observation<'a>;
    fn cleanup(&self) -> Observation<'_>;
    fn lifetime(&self) -> &Context;
}
impl Attempt for LaunchAttempt {
    fn cancel(&self) -> Result<()> {
        LaunchAttempt::cancel(self)
    }
    fn ready<'a>(&'a self, ctx: &'a Context) -> Observation<'a> {
        Box::pin(async move { self.wait(ctx).await.map(|_| ()) })
    }
    fn cleanup(&self) -> Observation<'_> {
        Box::pin(async move {
            let outcome = self.wait_cleanup(&Context::default()).await;
            if self.reaped_exit().is_some() {
                return outcome.map(|_| ());
            }
            confirm(outcome, self.started_nothing())
        })
    }
    fn lifetime(&self) -> &Context {
        LaunchAttempt::lifetime(self)
    }
}

// Only the creator can prove a definitive refusal before start. No
// unexplained zero result or absent handle can establish that case.
fn confirm(outcome: Result<Exit>, started_nothing: bool) -> Result<()> {
    match outcome {
        Ok(exit) if exit.reaped => Ok(()),
        Err(error) if started_nothing && !matches!(error, Error::OwnershipUncertain) => Ok(()),
        _ => Err(Error::OwnershipUncertain),
    }
}

#[derive(Default)]
struct Endpoint {
    stream: Option<UnixStream>,
    reader: Option<Waker>,
    writer: Option<Waker>,
}

struct Owner {
    endpoint: Mutex<Endpoint>,
    attempt: OnceLock<Box<dyn Attempt>>,
    closed: OnceLock<Result<()>>,
    done: watch::Sender<Option<Result<()>>>,
}

impl Owner {
    fn close(&self) -> Result<()> {
        let mut pending = [None, None];
        let result = self
            .closed
            .get_or_init(|| {
                let endpoint = std::mem::take(&mut *self.endpoint.lock().unwrap());
                pending = [endpoint.reader, endpoint.writer];
                let closed = endpoint.stream.map_or(Ok(()), |stream| {
                    nix::unistd::close(stream.into_std()?).map_err(io::Error::from)?;
                    Ok(())
                });
                // Always request termination even if local shutdown failed.
                let cancelled = self.attempt.get().map_or(Ok(()), |a| a.cancel());
                closed.and(cancelled)
            })
            .clone();
        for task in pending.into_iter().flatten() {
            task.wake();
        }
        result
    }
    fn finish(self: &Arc<Self>, registry: &Registry, outcome: Result<()>) {
        if outcome.is_ok() {
            registry
                .lock()
                .unwrap()
                .retain(|owner| !Arc::ptr_eq(owner, self));
        }
        self.done.send_replace(Some(outcome));
    }
}

struct Cleanup(Arc<Owner>);
impl Cleanup {
    async fn watch(self, registry: Registry) {
        let attempt = self.0.attempt.get().expect("accepted attempt");
        attempt.lifetime().cancelled().await;
        let closed = self.0.close();
        let result = attempt.cleanup().await;
        self.0.finish(&registry, result.and(closed));
    }
}
impl Drop for Cleanup {
    fn drop(&mut self) {
        // A runtime shutdown can abandon the observer, never certify cleanup.
        if self.0.done.borrow().is_none() {
            let _ = self.0.close();
            self.0
                .done
                .send_replace(Some(Err(Error::OwnershipUncertain)));
        }
    }
}

pub struct NicLaunch(Arc<Owner>);
pub struct BeginError {
    pub error: Error,
    pub launch: Option<NicLaunch>,
}
impl From<Error> for BeginError {
    fn from(error: Error) -> Self {
        Self {
            error,
            launch: None,
        }
    }
}
impl fmt::Debug for BeginError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("BeginError")
            .field("error", &self.error)
            .field("receipt", &self.launch.is_some())
            .finish()
    }
}
impl fmt::Display for BeginError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        self.error.fmt(f)
    }
}
impl std::error::Error for BeginError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        Some(&self.error)
    }
}

type Begin = std::result::Result<NicLaunch, BeginError>;
/// Must run inside a Tokio runtime with I/O and timers enabled. Keep any
/// receipt returned with an error and observe cleanup separately.
pub fn begin_nic_launch(ctx: &Context, spec: Spec) -> Begin {
    begin(
        &OWNERS,
        ctx,
        spec,
        UnixStream::pair,
        |ctx, spec, private| Ok(Box::new(attempt::begin_owned(ctx, spec, private)?)),
    )
}

fn begin(
    registry: &Registry,
    ctx: &Context,
    spec: Spec,
    pair: impl FnOnce() -> io::Result<(UnixStream, UnixStream)>,
    launch: impl FnOnce(&Context, Spec, OwnedFd) -> Result<Box<dyn Attempt>>,
) -> Begin {
    check(ctx)?;
    if ctx.deadline().is_none() {
        return Err(Error::Invalid.into());
    }
    spec.validate()?;
    tokio::runtime::Handle::try_current().map_err(|_| Error::Unsupported)?;
    let owner = Arc::new(Owner {
        endpoint: Mutex::default(),
        attempt: OnceLock::new(),
        closed: OnceLock::new(),
        done: watch::channel(None).0,
    });
    {
        let mut owners = registry.lock().unwrap();
        if owners.len() >= LIMIT {
            return Err(Error::SupervisorBudget.into());
        }
        owners.push(owner.clone());
    }
    let (parent, child) = match pair() {
        Ok(pair) => pair,
        Err(e) => {
            owner.finish(registry, Ok(()));
            return Err(Error::from(e).into());
        }
    };
    owner.endpoint.lock().unwrap().stream = Some(parent);
    let result = child
        .into_std()
        .map_err(|_| Error::OwnershipUncertain)
        .and_then(|stream| launch(ctx, spec, stream.into()));
    match result {
        Ok(attempt) => {
            let _ = owner.attempt.set(attempt);
            tokio::spawn(Cleanup(owner.clone()).watch(registry.clone()));
            Ok(NicLaunch(owner))
        }
        Err(error) => {
            let closed = owner.close();
            let cleanup = if matches!(error, Error::OwnershipUncertain) {
                Err(error.clone())
            } else {
                closed
            };
            owner.finish(registry, cleanup);
            Err(BeginError {
                error,
                launch: Some(NicLaunch(owner)),
            })
        }
    }
}

impl NicLaunch {
    pub fn close(&self) -> Result<()> {
        self.0.close()
    }
    pub async fn wait_ready(&self, ctx: &Context) -> Result<()> {
        self.0.attempt.get().ok_or(Error::Invalid)?.ready(ctx).await
    }
    pub async fn wait_cleanup(&self, ctx: &Context) -> Result<()> {
        let outcome = super::observe(ctx, self.0.done.subscribe()).await;
        check(ctx)?;
        outcome
    }
}

fn closed() -> io::Error {
    io::ErrorKind::NotConnected.into()
}

impl NicLaunch {
    /// One reader and one writer at a time. A close wakes both of them.
    pub async fn read(&self, b: &mut [u8]) -> io::Result<usize> {
        let mut b = ReadBuf::new(b);
        std::future::poll_fn(|cx| self.0.poll_read(cx, &mut b)).await?;
        Ok(b.filled().len())
    }
    /// A close wakes this too.
    pub async fn writable(&self) -> io::Result<()> {
        std::future::poll_fn(|cx| {
            let mut ep = self.0.endpoint.lock().unwrap();
            let ready = ep.stream.as_ref().ok_or_else(closed)?.poll_write_ready(cx);
            ep.writer = ready.is_pending().then(|| cx.waker().clone());
            ready
        })
        .await
    }
    /// What fits now, without waiting. A system takes a packet of a card in one
    /// piece or not at all, because it is below the low-water mark of the pair.
    pub fn try_write(&self, b: &[u8]) -> io::Result<usize> {
        let ep = self.0.endpoint.lock().unwrap();
        ep.stream.as_ref().ok_or_else(closed)?.try_write(b)
    }
}
// Keep the pending wakers so a concurrent lifecycle shutdown wakes both
// halves even after deregistration.
impl Owner {
    fn poll_read(&self, cx: &mut Task<'_>, b: &mut ReadBuf<'_>) -> Poll<io::Result<()>> {
        let mut ep = self.endpoint.lock().unwrap();
        let stream = ep.stream.as_mut().ok_or_else(closed)?;
        let result = Pin::new(stream).poll_read(cx, b);
        ep.reader = result.is_pending().then(|| cx.waker().clone());
        result
    }
    fn poll_write(&self, cx: &mut Task<'_>, b: &[u8]) -> Poll<io::Result<usize>> {
        let mut ep = self.endpoint.lock().unwrap();
        let stream = ep.stream.as_mut().ok_or_else(closed)?;
        let result = Pin::new(stream).poll_write(cx, b);
        ep.writer = result.is_pending().then(|| cx.waker().clone());
        result
    }
}
// A unique borrow serializes each direction.
impl AsyncRead for NicLaunch {
    fn poll_read(
        self: Pin<&mut Self>,
        cx: &mut Task<'_>,
        b: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        self.0.poll_read(cx, b)
    }
}
impl AsyncWrite for NicLaunch {
    fn poll_write(self: Pin<&mut Self>, cx: &mut Task<'_>, b: &[u8]) -> Poll<io::Result<usize>> {
        self.0.poll_write(cx, b)
    }
    fn poll_flush(self: Pin<&mut Self>, cx: &mut Task<'_>) -> Poll<io::Result<()>> {
        let mut ep = self.0.endpoint.lock().unwrap();
        let stream = ep.stream.as_mut().ok_or_else(closed)?;
        Pin::new(stream).poll_flush(cx)
    }
    fn poll_shutdown(self: Pin<&mut Self>, _: &mut Task<'_>) -> Poll<io::Result<()>> {
        Poll::Ready(self.close().map_err(io::Error::other))
    }
}
