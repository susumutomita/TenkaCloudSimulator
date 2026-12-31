//! One HTTP observation on an injected single-use transport. This consumes
//! the transport, unlike the persistent variant which only drains a child.
use super::{
    Error, OBSERVATION_TIMEOUT, Result, header,
    observer::{SLOTS, check},
    wire::Time,
};
use crate::qga::Context;
use std::{
    net::Ipv4Addr,
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
};
use tokio::{
    io::{AsyncRead, AsyncWrite, AsyncWriteExt},
    time::Instant,
};

#[cfg(test)]
mod tests;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Observation {
    pub status: u16,
    pub started_at: Time,
    pub received_at: Time,
}

/// Only an exact intentional cancellation is clean. In particular,
/// cancellation combined with a protocol error is Other.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Terminal {
    Cancelled,
    Other,
}

/// The owner supplies a fixed target and original lifetime independent of
/// channel teardown. begin_close requests idempotent, nonblocking shutdown;
/// close waits for it under the transport's original drain deadline and
/// retains unresolved work. commit must atomically fence live ownership,
/// revocation and the deadline again even after intentional channel closure.
pub trait Transport: Send + Sync + 'static {
    type Stream: AsyncRead + AsyncWrite + Send + Unpin;
    fn now(&self) -> Time;
    fn lifetime(&self) -> &Context;
    fn channel(&self) -> &Context;
    fn admission(&self) -> Result<()>;
    fn target(&self) -> (Ipv4Addr, u16);
    /// Cancellation may drop the dial future. The transport must retain
    /// any unfinished dial and join it before close can report success.
    fn dial(&self, ctx: &Context) -> impl Future<Output = Result<Self::Stream>> + Send;
    fn begin_close(&self);
    fn close(&self, ctx: &Context) -> impl Future<Output = Result<Terminal>> + Send;
    fn commit(&self, ctx: &Context, value: &Observation)
    -> impl Future<Output = Result<()>> + Send;
}

pub struct Observer<T> {
    owner: Arc<T>,
    path: &'static str,
    started: AtomicBool,
}

struct Call<'a, T: Transport> {
    ctx: Context,
    active: Option<&'a T>,
}
impl<T: Transport> Drop for Call<'_, T> {
    fn drop(&mut self) {
        self.ctx.cancel();
        if let Some(transport) = self.active {
            transport.begin_close();
        }
    }
}

impl<T: Transport> Observer<T> {
    pub fn new(owner: Arc<T>, path: &str) -> Result<Self> {
        let path = match path {
            "/" => "/",
            "/healthz" => "/healthz",
            _ => return Err(Error::Config),
        };
        owner.admission()?;
        Ok(Self {
            owner,
            path,
            started: AtomicBool::new(false),
        })
    }
    pub async fn observe(&self, parent: &Context) -> Result<Observation> {
        check(parent)?;
        self.owner.admission()?;
        let runtime = tokio::runtime::Handle::try_current().map_err(|_| Error::Closed)?;
        let slot = SLOTS.try_acquire().map_err(|_| Error::Capacity)?;
        if self.started.swap(true, Ordering::AcqRel) {
            return Err(Error::Capacity);
        }
        let owner = self.owner.clone();
        let path = self.path;
        let started = owner.now();
        let max = Instant::from_std(started.monotonic) + OBSERVATION_TIMEOUT;
        let limit = owner.channel().deadline().map_or(max, |d| d.min(max));
        let mut call = Call {
            ctx: parent.child(limit),
            active: Some(self.owner.as_ref()),
        };
        let ctx = call.ctx.clone();
        let task = runtime.spawn(async move {
            let _slot = slot;
            run(owner.as_ref(), &ctx, path, started).await
        });
        let result = tokio::select! {
            res=task=>res.map_err(|_|Error::Closed)?,
            _=call.ctx.cancelled()=>Err(Error::Cancelled),
            _=self.owner.lifetime().cancelled()=>Err(Error::Cancelled),
        };
        validate(self.owner.as_ref(), &call.ctx)?;
        call.active = None;
        result
    }
}

fn validate(owner: &impl Transport, ctx: &Context) -> Result<()> {
    check(ctx)?;
    check(owner.lifetime()).map_err(|_| Error::Cancelled)
}

async fn run(
    owner: &impl Transport,
    ctx: &Context,
    path: &str,
    started: Time,
) -> Result<Observation> {
    let receive = async {
        let mut stream = owner.dial(ctx).await?;
        let (ip, port) = owner.target();
        let observation = request(&mut stream, ip, port, path, started, || owner.now()).await?;
        validate(owner, ctx)?;
        owner.admission()?;
        Ok(observation)
    };
    // Detach channel cancellation immediately before our own teardown.
    // The original lifetime continues through the final publication.
    let received = tokio::select! {
        biased;
        _=ctx.cancelled()=>Err(check(ctx).unwrap_err()),
        _=owner.channel().cancelled()=>{ctx.cancel();Err(Error::Cancelled)},
        value=receive=>value,
    }
    .and_then(|value| {
        validate(owner, ctx)?;
        owner.admission()?;
        Ok(value)
    });
    let closed = owner.close(ctx).await;
    let (observation, terminal) = super::after_cleanup(received, closed)?;
    if terminal != Terminal::Cancelled {
        return Err(Error::HttpResponse);
    }
    validate(owner, ctx)?;
    owner.commit(ctx, &observation).await?;
    validate(owner, ctx)?;
    Ok(observation)
}

pub(super) async fn request(
    stream: &mut (impl AsyncRead + AsyncWrite + Unpin),
    ip: Ipv4Addr,
    port: u16,
    path: &str,
    started_at: Time,
    now: impl FnOnce() -> Time,
) -> Result<Observation> {
    let request = format!("GET {path} HTTP/1.1\r\nHost: {ip}:{port}\r\nConnection: close\r\n\r\n");
    if stream
        .write(request.as_bytes())
        .await
        .map_err(|_| Error::Io)?
        != request.len()
    {
        return Err(Error::Io);
    }
    let (status, received_at) = header::read(stream, now).await?;
    Ok(Observation {
        status,
        started_at,
        received_at,
    })
}
