//! One deadline-bound, exclusively acquired resource. No issuer is supplied.
//! Admission failure leaves ownership with the caller. After transfer, never
//! use the stream through another alias.
use super::{
    Error, Result,
    attachment::Descriptor,
    observer::check,
    operation::Observation,
    outcome::{self, Failure, Kind, Outcome},
};
use crate::{
    net::{
        arp::Responder,
        frame,
        packet::parse_tcp_frame,
        routes::{TcpDirection, TcpRoute, TcpRoutes},
        sessions::{MAX_PROBE_SESSIONS, PROBE_SOURCE_PORT, ProbeNic},
    },
    qga::Context,
};
use std::sync::{Arc, Mutex};
use tokio::{
    sync::{Mutex as Gate, RwLock, Semaphore, watch},
    time::Instant,
};

#[cfg(test)]
mod tests;
mod transaction;
#[cfg(test)]
pub(super) static SLOT_TEST: Gate<()> = Gate::const_new(());
static SLOTS: Semaphore = Semaphore::const_new(8);

pub type Permit = Box<dyn FnOnce() + Send>;
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Config {
    pub nic: ProbeNic,
    pub paths: Vec<String>,
    pub evidence_limit: usize,
}
pub enum Payload<'a> {
    Frame(TcpDirection, &'a [u8]),
    Observation(&'a Observation),
}
pub struct Acceptance<'a> {
    pub nic: &'a ProbeNic,
    pub descriptor: Option<&'a Descriptor>,
    pub payload: Payload<'a>,
}

/// The same issuer owns admission and publication. It must hold live
/// physical authority throughout synchronous apply, invoke it once or
/// refuse it, and enter revoke before acknowledging loss of authority.
/// Stream futures must not leave detached I/O after completion or drop.
/// Close must interrupt pending I/O without needing the transaction lock.
pub trait Resource: Send + Sync + 'static {
    fn admit_exchange(&self, ctx: &Context, client: u16, port: u16) -> Result<Permit>;
    fn transact(
        &self,
        ctx: &Context,
        inspection: Acceptance<'_>,
        apply: &mut dyn FnMut() -> Outcome,
    ) -> Outcome;
    fn read(&self, buf: &mut [u8]) -> impl Future<Output = Result<usize>> + Send;
    /// Ready when `deliver` is worth a try. A wrong guess does no harm.
    fn writable(&self) -> impl Future<Output = Result<()>> + Send;
    /// Called inside `transact`, so it never waits: the whole packet, or none of
    /// it and false. A part of a packet is an error, and nobody repeats it.
    fn deliver(&self, packet: &[u8]) -> Result<bool>;
    fn close(&self) -> impl Future<Output = Result<()>> + Send;
}
struct Policy {
    descriptor: Descriptor,
    passive: TcpRoutes,
    arp: Option<Responder>,
}
pub struct Session<R> {
    resource: Arc<R>,
    config: Config,
    policy: Option<Policy>,
    ctx: Context,
    attached: Mutex<bool>,
    gate: Gate<Vec<Observation>>,
    io: RwLock<()>,
    closed: watch::Sender<Option<Result<()>>>,
}

impl Config {
    fn route(&self, peer_port: u16, local_port: u16) -> TcpRoute {
        let n = &self.nic;
        TcpRoute {
            local_ip: n.local_ip,
            peer_ip: n.peer_ip,
            local_mac: n.local_mac,
            peer_mac: n.peer_mac,
            local_port,
            peer_port,
            any_peer_port: false,
        }
    }
    fn valid(&self) -> bool {
        (1..=1024).contains(&self.evidence_limit)
            && (1..=2).contains(&self.paths.len())
            && self.paths.iter().enumerate().all(|(i, p)| {
                matches!(p.as_str(), "/" | "/healthz") && !self.paths[..i].contains(p)
            })
            && (1..=8).contains(&self.nic.service_ports.len())
            && self.nic.service_ports.iter().enumerate().all(|(i, p)| {
                *p != 0
                    && !self.nic.service_ports[..i].contains(p)
                    && TcpRoutes::new(&[self.route(*p, PROBE_SOURCE_PORT)]).is_ok()
            })
    }
}
impl<R: Resource> Session<R> {
    pub fn new(ctx: &Context, resource: Arc<R>, config: Config) -> Result<Arc<Self>> {
        Self::transfer(ctx, resource, config, None)
    }
    pub(super) fn new_persistent(
        ctx: &Context,
        resource: Arc<R>,
        descriptor: Descriptor,
        passive: TcpRoutes,
        arp: Option<Responder>,
    ) -> Result<Arc<Self>> {
        Self::transfer(
            ctx,
            resource,
            descriptor.config.clone(),
            Some(Policy {
                descriptor,
                passive,
                arp,
            }),
        )
    }
    fn transfer(
        parent: &Context,
        resource: Arc<R>,
        config: Config,
        policy: Option<Policy>,
    ) -> Result<Arc<Self>> {
        let deadline = parent.deadline().ok_or(Error::OwnedSession)?;
        if parent.is_cancelled() || !config.valid() {
            return Err(Error::OwnedSession);
        }
        let runtime = tokio::runtime::Handle::try_current().map_err(|_| Error::OwnedSession)?;
        let session = Arc::new(Self {
            resource,
            config,
            policy,
            ctx: parent.child(deadline),
            attached: Mutex::new(false),
            gate: Gate::new(Vec::new()),
            io: RwLock::new(()),
            closed: watch::channel(None).0,
        });
        // Only confirmed closure releases a slot. Shutdown of the runtime,
        // panics and blocked cleanup never establish completion.
        SLOTS.try_acquire().map_err(|_| Error::Capacity)?.forget();
        let worker = session.clone();
        runtime.spawn(async move {
            worker.ctx.cancelled().await;
            worker.revoke();
            let result = worker.resource.close().await;
            let _io = worker.io.write().await;
            let _gate = worker.gate.lock().await;
            if result.is_ok() {
                SLOTS.add_permits(1);
            }
            worker.closed.send_replace(Some(result));
        });
        Ok(session)
    }
    pub fn lifetime(&self) -> &Context {
        &self.ctx
    }
    pub fn descriptor(&self) -> Option<&Descriptor> {
        self.policy.as_ref().map(|p| &p.descriptor)
    }
    pub(super) fn reserve_attachment(&self, ctx: &Context) -> Result<Descriptor> {
        let mut attached = self.attached.lock().map_err(|_| Error::OwnedSession)?;
        let d = self.descriptor().ok_or(Error::OwnedSession)?;
        if *attached || self.current(ctx).is_err() {
            return Err(Error::OwnedSession);
        }
        *attached = true;
        Ok(d.clone())
    }
    pub(super) fn publish_attachment(&self, ctx: &Context, publish: impl FnOnce()) -> Result<()> {
        let _state = self.attached.lock().map_err(|_| Error::OwnedSession)?;
        self.current(ctx)?;
        publish();
        Ok(())
    }
    pub fn admit_exchange(&self, ctx: &Context, client: u16, port: u16) -> Result<Permit> {
        self.resource.admit_exchange(ctx, client, port)
    }
    fn current(&self, ctx: &Context) -> Result<()> {
        if self.ctx.is_cancelled() {
            return Err(Error::OwnedSession);
        }
        check(ctx)
    }
    pub fn revoke(&self) {
        let _guard = self.attached.lock().unwrap_or_else(|e| e.into_inner());
        self.ctx.cancel();
    }
    /// The original terminal cause is retained independently of the
    /// DrainUncertain flag reported to waiters. None is unresolved.
    pub fn close_result(&self) -> Option<Result<()>> {
        *self.closed.borrow()
    }
    pub async fn wait(&self, ctx: &Context) -> Result<()> {
        let mut rx = self.closed.subscribe();
        tokio::select! {
            biased;
            result=rx.wait_for(|v|v.is_some())=>match result.ok().and_then(|r|*r){ Some(Ok(()))=>Ok(()),_=>Err(Error::DrainUncertain)},
            _=ctx.cancelled()=>check(ctx),
        }
    }
    pub async fn close(&self) -> Result<()> {
        self.revoke();
        self.wait(&Context::default()).await
    }
    /// For trusted transport use only. It joins I/O on close; packet authority
    /// must still be enforced through commit_frame.
    pub async fn read(&self, buf: &mut [u8]) -> Result<usize> {
        let _io = self.io.try_read().map_err(|_| Error::OwnedSession)?;
        self.current(&self.ctx)?;
        self.resource.read(buf).await
    }
}
