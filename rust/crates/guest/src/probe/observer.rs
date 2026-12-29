//! A single fixed request on an injected, private, persistent transport.
//! Admission, publication and the child all belong to that same owner.
use super::{
    Error, OBSERVATION_TIMEOUT, Result, header,
    operation::{Backend, DrainPending, Observation, Worker},
    wire::Time,
};
use crate::{
    net::routes::TcpRoute,
    qga::{self, Context},
};
use std::{
    sync::{Arc, OnceLock},
    time::Duration,
};
use tokio::{
    io::{AsyncRead, AsyncWrite, AsyncWriteExt},
    sync::{Semaphore, watch},
    time::Instant,
};

#[cfg(test)]
mod tests;

pub(super) static SLOTS: Semaphore = Semaphore::const_new(8);

/// Drain must retain the child until its pump and any outstanding dial
/// have both settled, including on cancellation and close failure.
pub trait Child: Send + Sync + 'static {
    type Stream: AsyncRead + AsyncWrite + Unpin + Send;
    fn route(&self) -> TcpRoute;
    fn admission(&self) -> Result<()>;
    fn dial(&self, ctx: &Context) -> impl Future<Output = Result<Self::Stream>> + Send;
    fn drain(self, ctx: &Context) -> impl Future<Output = Result<()>> + Send;
}

/// The trusted owner must propagate NIC, attachment and service cancellation
/// to its lifetime and independently check all three at admission. Commit
/// must atomically verify the live owner, policy, route and caller deadline
/// before publishing. Dropping Permit ends the exchange.
pub trait Transport: Send + Sync + 'static {
    type Probe: Child;
    type Permit: Send;
    fn now(&self) -> Time;
    fn allowed(&self, port: u16) -> bool;
    fn lifetime(&self) -> &Context;
    fn admission(&self) -> Result<()>;
    fn open(
        self: Arc<Self>,
        ctx: &Context,
        port: u16,
    ) -> impl Future<Output = Result<Self::Probe>> + Send;
    fn admit(
        &self,
        ctx: &Context,
        source: u16,
        port: u16,
    ) -> impl Future<Output = Result<Self::Permit>> + Send;
    fn commit(
        &self,
        ctx: &Context,
        observation: &Observation,
    ) -> impl Future<Output = Result<()>> + Send;
}

fn check(ctx: &Context) -> Result<()> {
    ctx.check().map_err(|e| match e {
        qga::Error::Deadline => Error::Deadline,
        _ => Error::Cancelled,
    })
}
struct Cancel(Context);
impl Drop for Cancel {
    fn drop(&mut self) {
        self.0.cancel();
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum WaitError {
    Config,
    Pending(DrainPending),
}

pub struct Observer<T> {
    owner: Arc<T>,
    port: u16,
    path: &'static str,
    started: OnceLock<watch::Sender<bool>>,
}

impl<T: Transport> Observer<T> {
    pub fn new(owner: Arc<T>, port: u16, path: &str) -> Result<Self> {
        let path = match path {
            "/" => "/",
            "/healthz" => "/healthz",
            _ => return Err(Error::Config),
        };
        if !owner.allowed(port) {
            return Err(Error::Config);
        }
        owner.admission()?;
        Ok(Self {
            owner,
            port,
            path,
            started: OnceLock::new(),
        })
    }
    pub async fn observe(&self, ctx: &Context) -> Result<Observation> {
        self.start(ctx, |_| {}).await
    }
    async fn start(
        &self,
        ctx: &Context,
        record: impl FnOnce(TcpRoute) + Send + 'static,
    ) -> Result<Observation> {
        check(ctx)?;
        self.owner.admission()?;
        let slot = SLOTS.try_acquire().map_err(|_| Error::Capacity)?;
        self.started
            .set(watch::channel(false).0)
            .map_err(|_| Error::Capacity)?;
        let done = self.started.get().expect("just admitted").clone();
        let owner = self.owner.clone();
        let (port, path) = (self.port, self.path);
        let started = owner.now();
        let lifetime = self.owner.lifetime();
        let limit = Instant::from_std(started.monotonic) + OBSERVATION_TIMEOUT;
        let bounded = Cancel(ctx.child(lifetime.deadline().map_or(limit, |d| d.min(limit))));
        let call = bounded.0.clone();
        // Dropping the caller cancels the request, never the worker. Its
        // capacity is held through exchange release even after timeout.
        let task = tokio::spawn(async move {
            let result = exchange(owner, &call, port, path, started, record).await;
            drop(slot);
            done.send_replace(true);
            result
        });
        let result = tokio::select! {
            res=task=>res.unwrap_or(Err(Error::Closed)),
            _=bounded.0.cancelled()=>Err(Error::Cancelled),
            _=lifetime.cancelled()=>Err(Error::Cancelled),
        };
        check(&bounded.0)?;
        self.owner.admission().map_err(|_| Error::Cancelled)?;
        result
    }
    async fn joined(&self) {
        if let Some(done) = self.started.get() {
            let _ = done.subscribe().wait_for(|v| *v).await;
        }
    }
    pub async fn wait(&self, ctx: &Context) -> std::result::Result<(), WaitError> {
        if self.started.get().is_none() {
            return Err(WaitError::Config);
        }
        let call = ctx.child(Instant::now() + Duration::from_secs(5));
        tokio::select! {
            biased;
            _=self.joined()=>Ok(()),
            _=call.cancelled()=>Err(WaitError::Pending(DrainPending(check(&call).unwrap_err()))),
        }
    }
}

async fn exchange<T: Transport>(
    owner: Arc<T>,
    ctx: &Context,
    port: u16,
    path: &'static str,
    started: Time,
    record: impl FnOnce(TcpRoute),
) -> Result<Observation> {
    let probe = owner.clone().open(ctx, port).await?;
    let route = probe.route();
    record(route);
    let mut permit = None;
    let received = async {
        permit = Some(owner.admit(ctx, route.local_port, port).await?);
        let mut stream = probe.dial(ctx).await?;
        let response = async {
            check(ctx)?;
            let request = format!(
                "GET {path} HTTP/1.1\r\nHost: {}:{port}\r\nConnection: close\r\n\r\n",
                route.peer_ip
            );
            let written = stream
                .write(request.as_bytes())
                .await
                .map_err(|_| Error::Io)?;
            if written != request.len() {
                return Err(Error::Io);
            }
            let (status, received_at) = header::read(&mut stream, || owner.now()).await?;
            check(ctx)?;
            owner.admission()?;
            probe.admission()?;
            Ok(Observation {
                route,
                path: path.into(),
                status: i32::from(status),
                started_at: started,
                received_at,
            })
        };
        tokio::select! {
            biased;
            _=ctx.cancelled()=>Err(check(ctx).unwrap_err()),
            res=response=>res,
        }
    }
    .await;
    let drained = probe.drain(ctx).await;
    let observation = received?;
    drained?;
    check(ctx)?;
    owner.admission()?;
    owner.commit(ctx, &observation).await?;
    check(ctx)?;
    drop(permit);
    Ok(observation)
}

/// Registry dispatch records the route even on failure. Publishing a
/// deadline is separate from certifying that the worker has settled.
pub struct Persistent<T>(pub Arc<T>);
impl<T: Transport> Backend for Persistent<T> {
    fn now(&self) -> Time {
        self.0.now()
    }
    fn deadline(&self) -> Option<std::time::Instant> {
        self.0.lifetime().deadline().map(Instant::into_std)
    }
    fn admission(&self) -> Result<()> {
        self.0.admission()
    }
    fn dispatch(&self, ctx: Context, worker: Worker) {
        let Ok(runtime) = tokio::runtime::Handle::try_current() else {
            worker.publish(Err(Error::Closed)).settle();
            ctx.cancel();
            return;
        };
        let snapshot = worker.snapshot();
        let observer = match Observer::new(self.0.clone(), snapshot.port, &snapshot.path) {
            Ok(o) => o,
            Err(e) => {
                worker.publish(Err(e)).settle();
                ctx.cancel();
                return;
            }
        };
        runtime.spawn(async move {
            let result = observer.start(&ctx, worker.route_recorder()).await;
            let receipt = worker.publish(result);
            observer.joined().await;
            receipt.settle();
            ctx.cancel();
        });
    }
}
