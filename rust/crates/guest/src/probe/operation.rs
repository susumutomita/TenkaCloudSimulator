//! Bounded per-incarnation observation registry. The only writer capability
//! goes to the trusted observer after retention. Lookups and waiters cannot
//! publish a result, renew its deadline or certify worker settlement.
use super::{
    Deadline, Error, Key, OBSERVATION_TIMEOUT, Result,
    scope::{Seal, Service},
    wire::Time,
};
use crate::{
    net::{routes::TcpRoute, sessions::MAX_PROBE_SESSIONS},
    qga::{self, Context},
};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex, OnceLock},
    time::{Duration, Instant, SystemTime},
};
use tokio::sync::watch;

#[cfg(test)]
mod tests;

pub const RETENTION: Duration = Duration::from_secs(60);
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Observation {
    pub route: TcpRoute,
    pub path: String,
    pub status: i32,
    pub started_at: Time,
    pub received_at: Time,
}
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Snapshot {
    pub key: Key,
    pub port: u16,
    pub path: String,
    pub started_at: Time,
    pub deadline: Time,
    /// True if a wall-only V1 limit won. The derived timer Instant cannot
    /// be projected as a qualified observation from the monotonic clock.
    pub deadline_epoch_only: bool,
    pub route: Option<TcpRoute>,
    pub result: Option<Result<Observation>>,
    pub settled: bool,
}

/// The owner must independently authorize observation and publication,
/// honor both revocation and the supplied deadline, and retain Settlement
/// until its worker actually exits. These methods never run under map locks.
pub trait Backend: Send + Sync {
    fn now(&self) -> Time;
    fn admission(&self) -> Result<()>;
    fn deadline(&self) -> Option<Instant> {
        None
    }
    fn dispatch(&self, ctx: Context, work: Worker);
}

#[derive(Clone)]
pub struct Operation(Arc<watch::Sender<Snapshot>>);
impl Operation {
    pub fn snapshot(&self) -> Snapshot {
        self.0.borrow().clone()
    }
    pub fn same(&self, other: &Operation) -> bool {
        Arc::ptr_eq(&self.0, &other.0)
    }
    async fn wait(&self, ctx: &Context, done: impl Fn(&Snapshot) -> bool) -> Result<Snapshot> {
        let mut receiver = self.0.subscribe();
        loop {
            {
                let current = receiver.borrow_and_update();
                if done(&current) {
                    return Ok(current.clone());
                }
            }
            tokio::select! {
            biased;
            _=ctx.cancelled()=>return Err(context_error(ctx)),
            change=receiver.changed()=>change.map_err(|_|Error::Closed)?,
            }
        }
    }
    pub async fn wait_result(&self, ctx: &Context) -> Result<Snapshot> {
        self.wait(ctx, |s| s.result.is_some()).await
    }
    pub async fn wait_settlement(&self, ctx: &Context) -> std::result::Result<(), DrainPending> {
        self.wait(ctx, |s| s.settled)
            .await
            .map(|_| ())
            .map_err(DrainPending)
    }
}

/// Waiting was interrupted. Neither the interruption nor the bounded
/// result is evidence that the worker has settled.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct DrainPending(pub Error);
impl DrainPending {
    pub fn is(&self, error: Error) -> bool {
        error == Error::DrainPending || error == self.0
    }
}
impl std::fmt::Display for DrainPending {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}\n{}", Error::DrainPending, self.0)
    }
}
impl std::error::Error for DrainPending {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        Some(&self.0)
    }
}

fn context_error(ctx: &Context) -> Error {
    match ctx.check() {
        Err(qga::Error::Deadline) => Error::Deadline,
        _ => Error::Cancelled,
    }
}
/// A dropped writer confers no proof of completion. Only a published
/// result may be followed by an explicit worker settlement.
pub struct Worker(Operation);
pub struct Settlement(Operation);
impl Worker {
    pub fn snapshot(&self) -> Snapshot {
        self.0.snapshot()
    }
    pub fn record_route(&mut self, route: TcpRoute) {
        self.route_recorder()(route);
    }
    pub(super) fn route_recorder(&self) -> impl Fn(TcpRoute) + Send + 'static + use<> {
        let op = self.0.clone();
        move |route| {
            op.0.send_modify(|s| {
                if !s.settled {
                    s.route.get_or_insert(route);
                }
            })
        }
    }
    pub fn publish(self, result: Result<Observation>) -> Settlement {
        self.0.0.send_modify(|s| s.result = Some(result));
        Settlement(self.0)
    }
}
impl Settlement {
    pub fn settle(self) {
        self.0.0.send_modify(|s| s.settled = true);
    }
}

#[derive(Clone)]
pub struct Registry {
    pub(super) backend: Arc<dyn Backend>,
    pub(super) ports: Arc<[u16]>,
    pub(super) seal: Arc<OnceLock<Arc<Seal>>>,
    map: Arc<Mutex<BTreeMap<Key, Entry>>>,
}
struct Entry {
    operation: Operation,
    target: Target,
    forget_after: Option<Deadline>,
}
#[derive(Clone)]
struct Target {
    seal: Option<Arc<Seal>>,
    name: String,
    port: u16,
    path: String,
}
impl Target {
    fn same(&self, other: &Target) -> bool {
        self.port == other.port
            && self.path == other.path
            && self.name == other.name
            && match (&self.seal, &other.seal) {
                (Some(a), Some(b)) => Arc::ptr_eq(a, b),
                (None, None) => true,
                _ => false,
            }
    }
}

impl Registry {
    pub fn new(ports: Vec<u16>, backend: Arc<dyn Backend>) -> Self {
        Self {
            backend,
            ports: ports.into(),
            seal: Arc::new(OnceLock::new()),
            map: Arc::new(Mutex::new(BTreeMap::new())),
        }
    }
    pub fn lookup(&self, key: Key) -> Option<Operation> {
        let map = self.map.lock().unwrap();
        let entry = map.get(&key)?;
        entry.target.seal.is_none().then(|| entry.operation.clone())
    }
    pub(super) fn scoped(&self, key: Key, seal: &Arc<Seal>) -> Option<(String, Operation)> {
        let map = self.map.lock().unwrap();
        let entry = map.get(&key)?;
        Arc::ptr_eq(entry.target.seal.as_ref()?, seal)
            .then(|| (entry.target.name.clone(), entry.operation.clone()))
    }
    pub fn start(&self, ctx: &Context, key: Key, port: u16, path: &str) -> Result<Operation> {
        // Duplicate identity is checked before validating even a conflicting
        // path. Never keep or copy unbounded caller input.
        if !matches!(path, "/" | "/healthz") {
            return Err(if self.map.lock().unwrap().contains_key(&key) {
                Error::Binding
            } else {
                Error::Config
            });
        }
        self.start_target(
            Some(ctx),
            ctx.deadline().map(|d| Deadline::Monotonic(d.into_std())),
            key,
            Target {
                seal: None,
                name: String::new(),
                port,
                path: path.into(),
            },
        )
    }
    pub(super) fn start_scoped(
        &self,
        ctx: Option<&Context>,
        deadline: Option<Deadline>,
        key: Key,
        seal: Arc<Seal>,
        service: &Service,
    ) -> Result<Operation> {
        self.start_target(
            ctx,
            deadline,
            key,
            Target {
                seal: Some(seal),
                name: service.name.clone(),
                port: service.port,
                path: service.path.clone(),
            },
        )
    }
    fn start_target(
        &self,
        ctx: Option<&Context>,
        caller: Option<Deadline>,
        key: Key,
        target: Target,
    ) -> Result<Operation> {
        let started_at = self.backend.now();
        if key == [0; 16] {
            return Err(Error::Config);
        }
        let Some(ctx) = ctx else {
            let map = self.map.lock().unwrap();
            let entry = map.get(&key).ok_or(Error::Config)?;
            if !entry.target.same(&target) {
                return Err(Error::Binding);
            }
            return Ok(entry.operation.clone());
        };
        if let Some(existing) = reserve(&mut self.map.lock().unwrap(), key, &target, started_at)? {
            return Ok(existing);
        }
        let scoped = target.seal.is_some();
        if scoped && caller.is_none() {
            return Err(Error::Config);
        }
        if scoped && ctx.check().is_err() {
            return Err(context_error(ctx));
        }
        let timer = caller.map(|d| absolute(started_at, d)).transpose()?;
        if scoped && caller.is_some_and(|d| !before(self.backend.now(), d)) {
            return Err(Error::Deadline);
        }
        let mut end = started_at
            .monotonic
            .checked_add(OBSERVATION_TIMEOUT)
            .ok_or(Error::Config)?;
        let mut deadline_epoch_only = false;
        if let Some(limit) = timer
            && limit < end
        {
            end = limit;
            deadline_epoch_only = matches!(caller, Some(Deadline::Epoch(_)));
        }
        if let Some(limit) = self.backend.deadline()
            && limit < end
        {
            end = limit;
            deadline_epoch_only = false;
        }
        let deadline = paired(started_at, end)?;
        // Retention always follows the original caller's time domain, even
        // when the observer timeout or NIC deadline shortens execution.
        let forget_after = caller.filter(|_| scoped).and_then(|d| match d {
            Deadline::Monotonic(t) => t.checked_add(RETENTION).map(Deadline::Monotonic),
            Deadline::Epoch(ms) => ms
                .checked_add(RETENTION.as_millis() as i64)
                .map(Deadline::Epoch),
        });
        let initial = Snapshot {
            key,
            port: target.port,
            path: target.path.clone(),
            started_at,
            deadline,
            deadline_epoch_only,
            route: None,
            result: None,
            settled: false,
        };
        let operation = Operation(Arc::new(watch::channel(initial).0));
        let now = self.backend.now();
        let allowed = self.ports.contains(&target.port);
        {
            let mut map = self.map.lock().unwrap();
            if let Some(existing) = reserve(&mut map, key, &target, now)? {
                return Ok(existing);
            }
            map.insert(
                key,
                Entry {
                    operation: operation.clone(),
                    target,
                    forget_after,
                },
            );
        }
        let worker = Worker(operation.clone());
        // Construction failures belong to the retained handle, not to
        // Start. No unlisted target reaches the observer, even on raw calls.
        let call = ctx.child(end.into());
        let admission = if allowed {
            self.backend.admission()
        } else {
            Err(Error::Config)
        };
        if let Err(e) = admission {
            worker.publish(Err(e)).settle();
        } else if call.is_cancelled() {
            worker.publish(Err(context_error(&call))).settle();
        } else {
            self.backend.dispatch(call, worker);
        }
        Ok(operation)
    }
}

fn reserve(
    map: &mut BTreeMap<Key, Entry>,
    key: Key,
    target: &Target,
    now: Time,
) -> Result<Option<Operation>> {
    if let Some(entry) = map.get(&key) {
        if !entry.target.same(target) {
            return Err(Error::Binding);
        }
        return Ok(Some(entry.operation.clone()));
    }
    if map.len() >= MAX_PROBE_SESSIONS {
        map.retain(|_, entry| {
            entry.forget_after.is_none_or(|d| before(now, d)) || !entry.operation.0.borrow().settled
        });
    }
    if map.len() >= MAX_PROBE_SESSIONS {
        return Err(Error::Capacity);
    }
    Ok(None)
}

fn before(now: Time, d: Deadline) -> bool {
    match d {
        Deadline::Monotonic(t) => now.monotonic < t,
        Deadline::Epoch(ms) => now
            .epoch
            .duration_since(SystemTime::UNIX_EPOCH)
            .map_or(true, |v| (v.as_millis() as i128) < i128::from(ms)),
    }
}

fn absolute(anchor: Time, deadline: Deadline) -> Result<Instant> {
    match deadline {
        Deadline::Monotonic(t) => Ok(t),
        Deadline::Epoch(ms) => {
            let d = Duration::from_millis(ms.try_into().map_err(|_| Error::Config)?);
            let wall = SystemTime::UNIX_EPOCH.checked_add(d).ok_or(Error::Config)?;
            let delta = wall
                .duration_since(anchor.epoch)
                .map_err(|_| Error::Deadline)?;
            anchor.monotonic.checked_add(delta).ok_or(Error::Config)
        }
    }
}
fn paired(anchor: Time, t: Instant) -> Result<Time> {
    let epoch = if t >= anchor.monotonic {
        anchor.epoch.checked_add(t - anchor.monotonic)
    } else {
        anchor.epoch.checked_sub(anchor.monotonic - t)
    }
    .ok_or(Error::Config)?;
    Ok(Time {
        epoch,
        monotonic: t,
    })
}
