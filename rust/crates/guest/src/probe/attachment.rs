//! A persistent owner and a passive service have independent cleanup
//! obligations. The injected transport takes the service only on success.
mod dial;
#[cfg(test)]
mod tests;
use super::{
    Error, Result,
    owned::{Config, Permit, Resource, Session},
    scope::{Binding, Scope, Service, valid_name},
};
use crate::{
    net::{
        arp,
        routes::{RouteError, TcpRoute, TcpRoutes},
        sessions::{MAX_PROBE_SESSIONS, PROBE_SOURCE_PORT},
    },
    qga::Context,
};
pub use dial::{DIAL_LIFETIME, Exchange, Opened};
use std::{fmt, sync::Arc};
use tokio::time::Instant;

/// Descriptor, stream and transaction must originate from the same exclusive
/// resource. A descriptor by itself is never authority to use an endpoint.
pub trait PersistentResource: Resource {
    fn persistent_descriptor(&self) -> Descriptor;
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Descriptor {
    pub config: Config,
    pub binding: Binding,
    pub services: Vec<Service>,
    pub passive: TcpRoute,
    pub arp: Option<arp::Config>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SessionError {
    Owner(Error),
    Route(RouteError),
    Arp(arp::Error),
}
impl std::error::Error for SessionError {}
impl fmt::Display for SessionError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Owner(e) => e.fmt(f),
            Self::Route(e) => e.fmt(f),
            Self::Arp(e) => e.fmt(f),
        }
    }
}
pub fn new_session<R: PersistentResource>(
    parent: &Context,
    resource: Arc<R>,
) -> std::result::Result<Arc<Session<R>>, SessionError> {
    let d = resource.persistent_descriptor();
    let n = &d.config.nic;
    let p = d.passive;
    let bad = SessionError::Owner(Error::OwnedSession);
    if !d.binding.valid()
        || !(1..=8).contains(&d.services.len())
        || !p.any_peer_port
        || p.peer_ip != n.peer_ip
        || p.peer_mac != n.peer_mac
        || p.local_mac != n.local_mac
        || (p.local_ip == n.local_ip
            && (PROBE_SOURCE_PORT..PROBE_SOURCE_PORT + MAX_PROBE_SESSIONS as u16)
                .contains(&p.local_port))
    {
        return Err(bad);
    }
    let routes = TcpRoutes::new(&[p]).map_err(SessionError::Route)?;
    for (i, v) in d.services.iter().enumerate() {
        if !valid_name(&v.name)
            || d.services[..i].iter().any(|s| s.name == v.name)
            || !n.service_ports.contains(&v.port)
            || !d.config.paths.contains(&v.path)
        {
            return Err(bad);
        }
    }
    let arp = if let Some(a) = d.arp {
        if a.guest_ip != n.peer_ip || a.guest_mac != n.peer_mac || a.gateway_mac != n.local_mac {
            return Err(bad);
        }
        Some(arp::Responder::new(a).map_err(SessionError::Arp)?)
    } else {
        None
    };
    Session::new_persistent(parent, resource, d, routes, arp).map_err(SessionError::Owner)
}

/// A trusted transport binds only the descriptor captured at issuance, and
/// enforces NIC, service and parent lifetime at every admission and commit.
pub trait Persistent: Send + Sync + 'static {
    type Probe: Exchange;
    fn lifetime(&self) -> &Context;
    fn bind(self: &Arc<Self>, descriptor: &Descriptor) -> Result<Scope>;
    fn begin_close(&self);
    fn close(&self, ctx: &Context) -> impl Future<Output = Result<()>> + Send;
    fn wait(&self, ctx: &Context) -> impl Future<Output = Result<()>> + Send;
    fn open(self: &Arc<Self>, ctx: &Context, port: u16) -> Result<Arc<Self::Probe>>;
}

/// Preserve every underlying error, in Go errors.Join order.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Failure(Vec<Error>);
impl Failure {
    pub fn causes(&self) -> &[Error] {
        &self.0
    }
    fn join(cause: Error, others: impl IntoIterator<Item = Error>) -> Self {
        Self(std::iter::once(cause).chain(others).collect())
    }
}
impl fmt::Display for Failure {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        for (i, e) in self.0.iter().enumerate() {
            if i != 0 {
                writeln!(f)?;
            }
            e.fmt(f)?;
        }
        Ok(())
    }
}
impl std::error::Error for Failure {}
impl From<Error> for Failure {
    fn from(err: Error) -> Self {
        Self(vec![err])
    }
}

pub struct Attachment<R: Resource, T: Persistent> {
    owner: Arc<Session<R>>,
    transport: Option<Arc<T>>,
    scope: Option<Scope>,
}
impl<R: Resource, T: Persistent> Attachment<R, T> {
    /// The service stays with its caller on constructor error. The trusted
    /// constructor must intersect the given expiry with its service lifetime,
    /// and use only owner.lifetime(), never the admission context, as parent.
    /// Any error after reservation carries the handle needed to join cleanup.
    pub fn attach(
        owner: Arc<Session<R>>,
        admission: &Context,
        until: Instant,
        make: impl FnOnce(Arc<Session<R>>, &Descriptor, Instant) -> Result<Arc<T>>,
    ) -> std::result::Result<Self, (Option<Self>, Error)> {
        let d = owner.reserve_attachment(admission).map_err(|e| (None, e))?;
        let mut h = Self {
            owner,
            transport: None,
            scope: None,
        };
        let result = (|| {
            let expiry =
                super::passive::deadline(Some(h.owner.lifetime()), Some(until), Instant::now())?;
            let t = make(h.owner.clone(), &d, expiry)?;
            h.transport = Some(t.clone());
            let scope = t.bind(&d)?;
            h.owner
                .publish_attachment(admission, || h.scope = Some(scope))
        })();
        if let Err(error) = result {
            h.owner.revoke();
            if let Some(t) = &h.transport {
                t.begin_close();
            }
            return Err((Some(h), error));
        }
        Ok(h)
    }
    pub fn scope(&self) -> Option<&Scope> {
        self.scope.as_ref()
    }
    pub fn service_transferred(&self) -> bool {
        self.transport.is_some()
    }
    pub async fn close(&self, ctx: &Context) -> std::result::Result<(), Failure> {
        self.owner.revoke();
        self.drain(ctx, true).await
    }
    pub async fn wait(&self, ctx: &Context) -> std::result::Result<(), Failure> {
        self.drain(ctx, false).await
    }
    async fn drain(&self, ctx: &Context, close: bool) -> std::result::Result<(), Failure> {
        let a = match &self.transport {
            Some(t) if close => t.close(ctx).await,
            Some(t) => t.wait(ctx).await,
            None => Ok(()),
        };
        let owner = self.owner.wait(ctx).await;
        drained(a, owner, self.owner.close_result())
    }
}

fn drained(
    transport: Result<()>,
    owner: Result<()>,
    receipt: Option<Result<()>>,
) -> std::result::Result<(), Failure> {
    let mut errors = Vec::new();
    errors.extend(transport.err());
    errors.extend(owner.err());
    if owner == Err(Error::DrainUncertain) {
        errors.extend(receipt.and_then(Result::err));
    }
    if errors.is_empty() {
        Ok(())
    } else {
        Err(Failure(errors))
    }
}
