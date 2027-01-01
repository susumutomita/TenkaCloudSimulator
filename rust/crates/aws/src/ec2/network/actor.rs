//! One registry per live database authority. Supply the same registry to
//! every constructor using it; there is no process-global network state.
//! Run lease, transact and begin_mutation on blocking workers. They can
//! wait for a queued writer, which needs an available async executor to
//! complete a revoke. Never park that executor on a synchronous gate.
use super::{Result, Scope, Snapshot};
use std::{
    collections::BTreeMap,
    sync::{
        Arc, Condvar, Mutex,
        atomic::{AtomicBool, Ordering},
    },
};
use tenka_sim_guest::qga::Context;
use tokio::sync::watch;

type Reader = dyn Fn(&Context, &Scope) -> Result<Snapshot> + Send + Sync;
type Actors = BTreeMap<(String, String), Arc<Actor>>;

pub struct Registry {
    actors: Mutex<Actors>,
    read: Arc<Reader>,
}
impl Registry {
    /// Read a fresh snapshot and release SQL before returning from read.
    pub fn new(
        read: impl Fn(&Context, &Scope) -> Result<Snapshot> + Send + Sync + 'static,
    ) -> Self {
        Self {
            actors: Mutex::default(),
            read: Arc::new(read),
        }
    }
    /// The state of a subnet and of security groups now, without a lease.
    pub fn snapshot(&self, ctx: &Context, scope: &Scope) -> Result<Snapshot> {
        (self.read)(ctx, scope)
    }
    pub fn owns(&self, lease: &Lease, region: &str, owner: &str) -> bool {
        self.actors
            .lock()
            .unwrap()
            .get(&(region.into(), owner.into()))
            .is_some_and(|actor| Arc::ptr_eq(actor, &lease.actor))
    }
    pub fn actor(&self, region: &str, owner: &str) -> Arc<Actor> {
        self.actors
            .lock()
            .unwrap()
            .entry((region.into(), owner.into()))
            .or_insert_with_key(|(region, owner)| {
                Arc::new(Actor {
                    region: region.clone(),
                    owner: owner.clone(),
                    read: self.read.clone(),
                    state: Mutex::default(),
                    ready: Condvar::new(),
                    changed: watch::channel(()).0,
                })
            })
            .clone()
    }
}

pub struct Actor {
    region: String,
    owner: String,
    read: Arc<Reader>,
    state: Mutex<State>,
    ready: Condvar,
    changed: watch::Sender<()>,
}
#[derive(Default)]
struct State {
    leases: Vec<Arc<Entry>>,
    readers: usize,
    waiting: usize,
    pending: usize,
    writing: bool,
}
struct Entry {
    snapshot: Mutex<Snapshot>,
    sealed: AtomicBool,
    seal_nic: Box<dyn Fn() + Send + Sync>,
    fixed: bool,
    isolated: bool,
}
impl Entry {
    fn mark(&self) -> bool {
        !self.sealed.swap(true, Ordering::SeqCst)
    }
}

pub struct Lease {
    actor: Arc<Actor>,
    entry: Arc<Entry>,
}

impl Drop for Lease {
    fn drop(&mut self) {
        self.close();
    }
}

impl Lease {
    /// Compare under the actor's read gate within transact. Currentness
    /// and the actual frame's policy must still be checked separately.
    pub fn matches_membership(&self, current: &Snapshot) -> bool {
        let retained = self.entry.snapshot.lock().unwrap();
        retained.region == current.region
            && retained.stack_id == current.stack_id
            && retained.vpc_id == current.vpc_id
            && retained.subnet_id == current.subnet_id
            && retained.seal == current.seal
    }
    pub fn active(&self) -> bool {
        !self.entry.sealed.load(Ordering::SeqCst)
    }
    pub fn close(&self) {
        if self.entry.mark() {
            (self.entry.seal_nic)();
        }
        self.actor
            .state
            .lock()
            .unwrap()
            .leases
            .retain(|r| !Arc::ptr_eq(r, &self.entry));
    }
    /// Keep the read gate through the actual admission callback. Mutations
    /// seal first and cannot finish until this callback returns.
    pub fn transact<T>(
        &self,
        ctx: &Context,
        apply: impl FnOnce(&Snapshot) -> Result<T>,
    ) -> Result<T> {
        let _permit = self.actor.enter();
        ctx.check()?;
        if !self.active() {
            return Err("network lease sealed".into());
        }
        let snapshot = self.entry.snapshot.lock().unwrap().clone();
        if self.entry.isolated {
            return apply(&snapshot);
        }
        let current = (self.actor.read)(ctx, &snapshot.scope())?;
        if current.seal != snapshot.seal {
            return Err("network state changed".into());
        }
        if !self.active() {
            return Err("network lease sealed".into());
        }
        apply(&current)
    }
}

struct Read<'a>(&'a Actor);
impl Drop for Read<'_> {
    fn drop(&mut self) {
        let mut state = self.0.state.lock().unwrap();
        state.readers -= 1;
        if state.readers == 0 {
            self.0.signal();
        }
    }
}

/// A queued writer cancels its reservation on drop, including when an
/// asynchronous revoke is abandoned while waiting for a frame.
#[must_use]
pub struct Guard<'a> {
    actor: &'a Actor,
    mutation: bool,
    acquired: bool,
}
impl Drop for Guard<'_> {
    fn drop(&mut self) {
        let mut state = self.actor.state.lock().unwrap();
        if self.acquired {
            state.writing = false;
        } else {
            state.waiting -= 1;
        }
        if self.mutation {
            state.pending -= 1;
        }
        self.actor.signal();
    }
}

impl Actor {
    fn signal(&self) {
        self.ready.notify_all();
        self.changed.send_replace(());
    }
    fn enter(&self) -> Read<'_> {
        let mut state = self.state.lock().unwrap();
        while state.writing || state.waiting != 0 {
            state = self.ready.wait(state).unwrap();
        }
        state.readers += 1;
        Read(self)
    }
    pub fn lease(
        self: &Arc<Self>,
        ctx: &Context,
        subnet: &str,
        groups: &[String],
        fixed: bool,
        seal_nic: impl Fn() + Send + Sync + 'static,
    ) -> Result<Lease> {
        let _permit = self.enter();
        ctx.check()?;
        let mut scope = Scope {
            region: self.region.clone(),
            owner: self.owner.clone(),
            subnet: subnet.into(),
            groups: groups.to_vec(),
        };
        let snapshot = (self.read)(ctx, &scope)?;
        scope.groups.sort();
        if snapshot.scope() != scope || snapshot.seal.is_empty() {
            return Err("network state changed".into());
        }
        let mut state = self.state.lock().unwrap();
        if state.pending != 0 {
            return Err("network mutation in progress".into());
        }
        Ok(self.register(&mut state, snapshot, fixed, false, seal_nic))
    }
    pub fn isolated(self: &Arc<Self>, seal_nic: impl Fn() + Send + Sync + 'static) -> Lease {
        let snapshot = Snapshot {
            region: self.region.clone(),
            stack_id: self.owner.clone(),
            subnet_cidr: "10.130.0.0/24".into(),
            gateway_ipv4: "10.130.0.1".into(),
            ..Snapshot::default()
        };
        self.register(
            &mut self.state.lock().unwrap(),
            snapshot,
            false,
            true,
            seal_nic,
        )
    }
    fn register(
        self: &Arc<Self>,
        state: &mut State,
        snapshot: Snapshot,
        fixed: bool,
        isolated: bool,
        seal_nic: impl Fn() + Send + Sync + 'static,
    ) -> Lease {
        let entry = Arc::new(Entry {
            snapshot: Mutex::new(snapshot),
            sealed: AtomicBool::new(false),
            seal_nic: Box::new(seal_nic),
            fixed,
            isolated,
        });
        state.leases.push(entry.clone());
        Lease {
            actor: self.clone(),
            entry,
        }
    }

    /// Preflight first. Hold this guard from before opening a transaction
    /// through commit or rollback. Seal callbacks must never block or take
    /// this gate. A failed write cannot revive a sealed lease.
    pub fn begin_mutation(&self, policy_change: bool) -> Result<Guard<'_>> {
        let mut state = self.state.lock().unwrap();
        if policy_change
            && state
                .leases
                .iter()
                .any(|e| e.fixed && !e.sealed.load(Ordering::SeqCst))
        {
            return Err("live NIC policy updates are unsupported".into());
        }
        state.pending += 1;
        state.waiting += 1;
        let mut guard = Guard {
            actor: self,
            mutation: true,
            acquired: false,
        };
        let callbacks = state
            .leases
            .iter()
            .filter(|e| e.mark())
            .cloned()
            .collect::<Vec<_>>();
        drop(state);
        for entry in callbacks {
            (entry.seal_nic)();
        }
        let mut state = self.state.lock().unwrap();
        while state.writing || state.readers != 0 {
            state = self.ready.wait(state).unwrap();
        }
        state.waiting -= 1;
        state.writing = true;
        guard.acquired = true;
        Ok(guard)
    }

    /// Runs a change that takes rules from a security group. Live leases pause
    /// for it and follow the rules that it leaves. An open connection goes on.
    pub async fn follow(&self, ctx: &Context, change: impl FnOnce()) -> Result<()> {
        self.revoke_ingress(ctx, |scopes| {
            change();
            // The change is there. The time of the wait does not count any more.
            let read = Context::default();
            let rules = scopes.iter().map(|scope| (self.read)(&read, scope));
            Ok(((), rules.collect::<Result<_>>()?))
        })
        .await
    }

    /// The only mutation that follows live leases. The adapter must supply
    /// snapshots read in this same write transaction in the given order,
    /// and report success only after a confirmed commit. Never call on dry run.
    pub async fn revoke_ingress<T>(
        &self,
        ctx: &Context,
        commit: impl FnOnce(&[Scope]) -> Result<(T, Vec<Snapshot>)>,
    ) -> Result<T> {
        let mut changes = self.changed.subscribe();
        self.state.lock().unwrap().waiting += 1;
        let mut guard = Guard {
            actor: self,
            mutation: false,
            acquired: false,
        };
        let leases = loop {
            ctx.check()?;
            {
                let mut state = self.state.lock().unwrap();
                if state.readers == 0 && !state.writing {
                    state.waiting -= 1;
                    state.writing = true;
                    guard.acquired = true;
                    break state.leases.clone();
                }
            }
            tokio::select! {
                _=ctx.cancelled()=>ctx.check()?,
                change=changes.changed()=>change?,
            }
        };
        let scopes: Vec<_> = leases
            .iter()
            .map(|l| l.snapshot.lock().unwrap().scope())
            .collect();
        let (value, updates) = commit(&scopes)?;
        if updates.len() != leases.len()
            || updates
                .iter()
                .zip(&scopes)
                .any(|(s, scope)| s.scope() != *scope || s.seal.is_empty())
        {
            return Err("network state changed".into());
        }
        for (lease, next) in leases.iter().zip(updates) {
            *lease.snapshot.lock().unwrap() = next;
        }
        Ok(value)
    }
}
