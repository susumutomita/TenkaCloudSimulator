//! Purely logical admission and bounded queues for one private NIC incarnation.
//! A successful classification or drain says nothing about physical ownership.
//! The caller independently fences the guest lease and policy at delivery.
mod delivery;
mod state;
#[cfg(test)]
mod tests;

use super::{
    frame::{MAX_FRAME_BYTES, MIN_FRAME_BYTES},
    packet::{TcpPacket, parse_tcp_frame},
    routes::{MAX_TCP_ROUTES, RouteError, TcpDirection, TcpRoute, TcpRoutes},
};
use crate::qga::Context;
use state::Registry;
use std::{
    collections::VecDeque,
    fmt,
    net::Ipv4Addr,
    sync::{Arc, Mutex},
    time::Duration,
};
use tokio::sync::{Notify, Semaphore, SemaphorePermit, watch};
use tokio::time::Instant;

pub const MAX_PROBE_SESSIONS: usize = 1024;
pub const MAX_ACTIVE_PROBE_SESSIONS: usize = 8;
pub const PROBE_SOURCE_PORT: u16 = 40000;
pub const MAX_PROBE_SESSION_LIFETIME: Duration = Duration::from_secs(10);
pub const MAX_NIC_SESSION_LIFETIME: Duration = Duration::from_secs(24 * 3600);
pub const TUPLE_QUARANTINE: Duration = Duration::from_secs(4 * 60);
pub const MAX_SESSION_FRAMES: usize = 8192;
pub const MAX_SESSION_BYTES: usize = 2 << 20;
const QUEUE_SIZE: usize = 64;
/// At most eight registries in the process.
#[cfg(not(test))]
fn registries() -> &'static Semaphore {
    static ALL: Semaphore = Semaphore::const_new(8);
    &ALL
}
/// Each test has its own eight: tests run side by side in one process.
#[cfg(test)]
fn registries() -> &'static Semaphore {
    thread_local!(static ALL: &'static Semaphore = Box::leak(Box::new(Semaphore::new(8))));
    ALL.with(|all| *all)
}

#[derive(Debug, PartialEq, Eq, Clone)]
pub enum ProbeError {
    Session,
    Closed,
    Capacity,
    Busy,
    DrainPending,
    Deadline,
    Cancelled,
    FrameSize,
    Route(RouteError),
    Delivery,
    Joined(Box<Self>, Box<Self>),
}
impl fmt::Display for ProbeError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            Self::Session => "invalid private TCP session",
            Self::Closed => "private TCP session admission revoked",
            Self::Capacity => "private TCP session capacity exhausted",
            Self::Busy => "private NIC delivery already pending",
            Self::DrainPending => "private TCP session work has not drained",
            Self::Deadline => "context deadline exceeded",
            Self::Cancelled => "context canceled",
            Self::FrameSize => "guest Ethernet frame length out of bounds",
            Self::Delivery => "private NIC delivery failed",
            Self::Route(e) => return e.fmt(f),
            Self::Joined(a, b) => return write!(f, "{a}\n{b}"),
        })
    }
}
impl std::error::Error for ProbeError {}
impl ProbeError {
    /// A late error can represent both a cancelled call and revoked admission.
    pub fn is(&self, cause: &Self) -> bool {
        self == cause || matches!(self,Self::Joined(a,b) if a.is(cause)||b.is(cause))
    }
    fn join(self, other: Self) -> Self {
        Self::Joined(Box::new(self), Box::new(other))
    }
    fn interrupted(self, ctx: &Context) -> Self {
        match check(ctx) {
            Err(err) => self.join(err),
            Ok(()) => self,
        }
    }
}
pub type Result<T> = std::result::Result<T, ProbeError>;

fn check(ctx: &Context) -> Result<()> {
    ctx.check().map_err(|e| match e {
        crate::qga::Error::Deadline => ProbeError::Deadline,
        _ => ProbeError::Cancelled,
    })
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ProbeNic {
    pub local_ip: Ipv4Addr,
    pub peer_ip: Ipv4Addr,
    pub local_mac: [u8; 6],
    pub peer_mac: [u8; 6],
    pub service_ports: Vec<u16>,
}
impl ProbeNic {
    fn route(&self, index: usize, port: u16) -> TcpRoute {
        TcpRoute {
            local_ip: self.local_ip,
            peer_ip: self.peer_ip,
            local_mac: self.local_mac,
            peer_mac: self.peer_mac,
            local_port: PROBE_SOURCE_PORT + index as u16,
            peer_port: port,
            any_peer_port: false,
        }
    }
    fn validate(&self) -> Result<()> {
        if !(1..=MAX_TCP_ROUTES).contains(&self.service_ports.len()) {
            return Err(ProbeError::Session);
        }
        let mut routes = Vec::new();
        for (i, &port) in self.service_ports.iter().enumerate() {
            if self.service_ports[..i].contains(&port) {
                return Err(ProbeError::Session);
            }
            routes.push(self.route(0, port));
        }
        TcpRoutes::new(&routes).map_err(ProbeError::Route)?;
        if self.local_ip.is_link_local() {
            return Err(ProbeError::Session);
        }
        Ok(())
    }
}

struct Life {
    ctx: Context,
    deadline: Instant,
    drained: watch::Sender<bool>,
}
impl Life {
    fn new(parent: &Context, end: Instant) -> Result<Self> {
        let ctx = parent.child(end);
        check(&ctx)?;
        Ok(Self {
            deadline: ctx.deadline().unwrap_or(end),
            ctx,
            drained: watch::channel(false).0,
        })
    }
    async fn wait(&self, ctx: &Context) -> Result<()> {
        if *self.drained.borrow() {
            return Ok(());
        }
        let mut done = self.drained.subscribe();
        let bound = ctx.child(Instant::now() + Duration::from_secs(5));
        tokio::select! {
            biased;
            result=done.wait_for(|v|*v)=>result.map(|_|()).map_err(|_|ProbeError::DrainPending),
            _=bound.cancelled()=>Err(ProbeError::DrainPending.interrupted(&bound)),
        }
    }
}
struct Lease {
    life: Life,
    ready: Notify,
    route: TcpRoute,
}
impl Lease {
    fn index(&self) -> usize {
        usize::from(self.route.local_port - PROBE_SOURCE_PORT)
    }
}

#[derive(Clone)]
pub struct TcpProbeSessions {
    life: Arc<Life>,
    state: Arc<Mutex<Registry>>,
}

#[derive(Clone)]
pub struct TcpProbeSession {
    registry: TcpProbeSessions,
    lease: Arc<Lease>,
}
impl TcpProbeSessions {
    pub fn new(ctx: &Context, nic: ProbeNic, deadline: Instant) -> Result<Self> {
        check(ctx)?;
        let now = Instant::now();
        if deadline > now + MAX_NIC_SESSION_LIFETIME
            || !(1..=MAX_TCP_ROUTES).contains(&nic.service_ports.len())
        {
            return Err(ProbeError::Session);
        }
        if deadline <= now {
            return Err(ProbeError::Deadline);
        }
        nic.validate()?;
        let permit = registries()
            .try_acquire()
            .map_err(|_| ProbeError::Capacity)?;
        let life = Arc::new(Life::new(ctx, deadline)?);
        let registry = Self {
            state: Arc::new(Mutex::new(Registry::new(life.clone(), nic, permit))),
            life,
        };
        let watcher = registry.clone();
        tokio::spawn(async move {
            watcher.lifetime().cancelled().await;
            watcher.state.lock().unwrap().watch_registry();
        });
        Ok(registry)
    }

    pub fn open(&self, ctx: &Context, port: u16) -> Result<TcpProbeSession> {
        check(ctx)?;
        let lease = self.state.lock().unwrap().open(ctx, port)?;
        let session = TcpProbeSession {
            registry: self.clone(),
            lease,
        };
        let watcher = session.clone();
        tokio::spawn(async move {
            watcher.lifetime().cancelled().await;
            watcher
                .registry
                .state
                .lock()
                .unwrap()
                .watch_session(&watcher.lease);
        });
        Ok(session)
    }

    pub fn lifetime(&self) -> &Context {
        &self.life.ctx
    }
    pub fn revoke(&self) {
        self.state.lock().unwrap().close();
    }
    pub async fn wait(&self, ctx: &Context) -> Result<()> {
        self.life.wait(ctx).await
    }
    pub fn route_incoming(&self, frame: &[u8]) -> Result<bool> {
        self.state.lock().unwrap().incoming(frame)
    }
}
impl TcpProbeSession {
    pub fn route(&self) -> TcpRoute {
        self.lease.route
    }
    pub fn lifetime(&self) -> &Context {
        &self.lease.life.ctx
    }
    pub fn revoke(&self) {
        if let Some(record) = self.registry.state.lock().unwrap().record(&self.lease) {
            record.close();
        }
    }
    pub async fn wait(&self, ctx: &Context) -> Result<()> {
        self.lease.life.wait(ctx).await
    }
}
