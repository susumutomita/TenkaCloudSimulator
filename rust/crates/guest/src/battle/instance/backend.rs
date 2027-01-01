//! One canonical VM per actor. A durable reservation never conveys a live
//! process handle. Only an exact, retained preparation can be transferred.
mod provider;
pub use provider::{Control, Preparation, Process, Provider, Receipt};
#[cfg(test)]
mod tests;

use super::LEASE;
use crate::{
    lease::{self, Action, Disposition, Intent, Observation, Pending, State},
    qga::Context,
    qmp,
    vm::prepare::Record,
};
use anyhow::{Context as _, Result, ensure};
use std::{
    io,
    sync::{Arc, Mutex, Once, OnceLock},
};
use tokio::{runtime::Handle, time::Instant};

const PENDING: &str = "guest attachment is sealed or requires reconciliation";
type Outcome = (Disposition, Option<io::Error>);
pub type Handles<P> = (Arc<<P as Provider>::Process>, Arc<<P as Provider>::Control>);

pub struct Backend<P: Provider>(Arc<Actor<P>>);
struct Actor<P: Provider> {
    owner: P::Owner,
    provider: Arc<P>,
    lifetime: Context,
    resources: Mutex<Resources<P>>,
    runtime: OnceLock<Handle>,
    seal: Once,
}
struct Resources<P: Provider> {
    intent: Option<Intent>,
    prepared: Option<Arc<P::Prepared>>,
    process: Option<Arc<P::Process>>,
    control: Option<Arc<P::Control>>,
    state: State,
    running: bool,
    consumed: bool,
}

impl<P: Provider> Backend<P> {
    pub fn new(lifetime: &Context, provider: Arc<P>, owner: P::Owner) -> Result<Self> {
        let deadline = lifetime.deadline().context(LEASE)?;
        ensure!(deadline > Instant::now(), LEASE);
        provider.initialize(&owner)?;
        Ok(Self(Arc::new(Actor {
            owner,
            provider,
            lifetime: lifetime.child(deadline),
            runtime: OnceLock::new(),
            seal: Once::new(),
            resources: Mutex::new(Resources {
                intent: None,
                prepared: None,
                process: None,
                control: None,
                state: State::Unknown,
                running: false,
                consumed: false,
            }),
        })))
    }

    pub fn lifetime(&self) -> &Context {
        &self.0.lifetime
    }
    pub fn prepared(&self) -> Option<Arc<P::Prepared>> {
        self.0.resources.lock().unwrap().prepared.clone()
    }
    pub fn process(&self) -> Option<Arc<P::Process>> {
        self.0.resources.lock().unwrap().process.clone()
    }

    /// After the launch attempt has ended, reconcile incomplete startup.
    /// A running phase may still register a process even when none is present.
    pub async fn wait_cleanup(&self, ctx: &Context) -> Result<()> {
        let process = {
            let r = self.0.resources.lock().unwrap();
            ensure!(!r.running, PENDING);
            r.process.clone()
        };
        if let Some(process) = process {
            process.wait_cleanup(ctx).await?;
        }
        Ok(())
    }

    pub fn take_acquired(
        &self,
        owner: &P::Owner,
        intent: &Intent,
        p: &Arc<P::Prepared>,
    ) -> Result<Handles<P>> {
        let mut r = self.0.resources.lock().unwrap();
        ensure!(
            !self.lifetime().is_cancelled()
                && &self.0.owner == owner
                && r.prepared.as_ref().is_some_and(|a| Arc::ptr_eq(a, p))
                && r.state == State::Acquired
                && !r.running
                && !r.consumed
                && r.intent.as_ref().is_some_and(|i| i.fence == intent.fence)
                && p.record().lease == intent.lease,
            LEASE
        );
        let handles = (
            r.process.clone().context(LEASE)?,
            r.control.clone().context(LEASE)?,
        );
        r.consumed = true;
        Ok(handles)
    }

    /// Stop admission synchronously, then request close outside all callback
    /// locks. Only an observed process join can establish cleanup.
    pub fn seal_nic(&self) {
        self.0.lifetime.cancel();
        if let Some(rt) = self.0.runtime.get() {
            self.0.seal.call_once(|| {
                let actor = self.0.clone();
                rt.spawn(async move {
                    let (process, control) = actor.handles();
                    if let Some(p) = process {
                        let _ = p.close();
                    }
                    if let Some(c) = control {
                        let _ = c.close().await;
                    }
                });
            });
        }
    }
}

impl<P: Provider> Resources<P> {
    fn valid_next(&self, i: &Intent) -> bool {
        if i.action == Action::Acquire {
            return i.operation == 1 && i.lease.is_empty() && self.intent.is_none();
        }
        let (Some(old), Some(p)) = (&self.intent, &self.prepared) else {
            return false;
        };
        i.fence == old.fence
            && i.lease == p.record().lease
            && i.operation == old.operation + 1
            && matches!(
                (i.action, i.operation, self.state),
                (Action::Contain, 2, State::Acquired) | (Action::Release, 3, State::Contained)
            )
    }
}

fn failure(d: Disposition, message: &'static str) -> Outcome {
    (d, Some(io::Error::other(message)))
}

impl<P: Provider> lease::Backend for Backend<P> {
    type Error = io::Error;
    fn dispatch<'a>(&'a self, ctx: &'a Context, i: Intent) -> Pending<'a, Outcome> {
        Box::pin(async move {
            if i.fence.len() != 64
                || !i
                    .fence
                    .bytes()
                    .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
            {
                return failure(Disposition::Rejected, LEASE);
            }
            let Ok(rt) = Handle::try_current() else {
                return failure(Disposition::Rejected, LEASE);
            };
            let actor = &self.0;
            {
                let mut r = actor.resources.lock().unwrap();
                if r.running {
                    return failure(Disposition::Uncertain, PENDING);
                }
                if r.intent.as_ref() == Some(&i) {
                    return (Disposition::Uncertain, None);
                }
                if !r.valid_next(&i) {
                    return failure(Disposition::Rejected, LEASE);
                }
                if let Err(e) =
                    actor
                        .provider
                        .reserve(ctx, &actor.owner, r.intent.as_ref(), &i, 1024)
                {
                    return (Disposition::Uncertain, Some(io::Error::other(e)));
                }
                actor.runtime.get_or_init(|| rt.clone());
                r.intent = Some(i.clone());
                r.running = true;
                r.state = State::Unknown;
            }
            // Dropping an awaiting caller cancels the phase, not the worker
            // that must still retain partial receipts and finish reconciliation.
            let phase = Phase(actor.clone());
            let scope = ctx.scoped();
            let _cancel = Cancel(scope.clone());
            match rt.spawn(async move { phase.run(&scope, &i).await }).await {
                Ok(Ok(())) => (Disposition::Accepted, None),
                Ok(Err(e)) => (Disposition::Uncertain, Some(io::Error::other(e))),
                Err(e) => (Disposition::Uncertain, Some(io::Error::other(e))),
            }
        })
    }
    fn observe<'a>(&'a self, ctx: &'a Context, i: Intent) -> Pending<'a, io::Result<Observation>> {
        Box::pin(async move {
            if ctx.is_cancelled() {
                return Err(io::Error::other(LEASE));
            }
            let r = self.0.resources.lock().unwrap();
            if !r.running
                && r.intent.as_ref() == Some(&i)
                && r.process.is_some()
                && r.state != State::Unknown
                && let Some(p) = &r.prepared
            {
                return Ok(Observation {
                    intent: i,
                    lease: p.record().lease.clone(),
                    state: r.state,
                });
            }
            Ok(Observation {
                intent: i,
                lease: String::new(),
                state: State::Unknown,
            })
        })
    }
}

struct Cancel(Context);
impl Drop for Cancel {
    fn drop(&mut self) {
        self.0.cancel();
    }
}
struct Phase<P: Provider>(Arc<Actor<P>>);
impl<P: Provider> Drop for Phase<P> {
    fn drop(&mut self) {
        self.0.resources.lock().unwrap().running = false;
    }
}
impl<P: Provider> Phase<P> {
    async fn run(self, ctx: &Context, i: &Intent) -> Result<()> {
        let state = match i.action {
            Action::Acquire => {
                self.0.acquire(ctx, i).await?;
                State::Acquired
            }
            Action::Contain => {
                self.0.stop(ctx).await?;
                State::Contained
            }
            Action::Release => {
                self.0.stop(ctx).await?;
                State::Released
            }
        };
        let mut r = self.0.resources.lock().unwrap();
        ensure!(r.intent.as_ref() == Some(i), LEASE);
        r.state = state;
        Ok(())
    }
}
mod lifecycle;

impl<P: Provider> Backend<P> {
    /// Only for an acquired stack whose launch ended before NIC reservation.
    /// No terminal state is emitted by seal alone. The adapter must compare
    /// the same plan, owner and preparation in seal_pending before persisting.
    pub async fn record_pre_nic_exit(
        &self,
        ctx: &Context,
        owner: &P::Owner,
        persist: impl FnOnce(&Record, &str) -> Result<()>,
    ) -> Result<()> {
        ctx.check()?;
        ensure!(
            &self.0.owner == owner && self.lifetime().is_cancelled(),
            LEASE
        );
        let acquired = || -> Result<_> {
            let r = self.0.resources.lock().unwrap();
            ensure!(
                !r.running && !r.consumed && r.state == State::Acquired,
                PENDING
            );
            let prepared = r.prepared.clone().context(LEASE)?;
            ensure!(
                r.intent.as_ref() == Some(&prepared.record().intent)
                    && crate::vm::recover::valid_receipt(prepared.record()),
                LEASE
            );
            Ok((prepared, r.process.clone().context(PENDING)?))
        };
        let (prepared, process) = acquired()?;
        process.wait_cleanup(ctx).await?;
        ctx.check()?;
        let (current, joined) = acquired()?;
        ensure!(
            Arc::ptr_eq(&prepared, &current) && Arc::ptr_eq(&process, &joined),
            LEASE
        );
        let record = prepared.record();
        persist(record, &super::retirement::stopped(record))
    }
}
