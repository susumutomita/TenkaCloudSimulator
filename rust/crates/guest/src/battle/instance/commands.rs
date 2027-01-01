//! Dispatch on the retained QGA owner only after a durable, unique reservation.
//! No journal transaction survives a provider lookup or any agent RPC.
use crate::{
    command::{
        self, DurableBackend, DurableIntent as Intent, DurableObservation as Observed,
        DurableState as State,
    },
    qga::{self, Context},
};
use anyhow::{Context as _, Result, ensure};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex},
    time::Duration,
};
use tokio::{sync::watch, time::Instant};

mod worker;
pub use worker::Owner;
#[cfg(test)]
use worker::completed;
#[cfg(test)]
mod tests;

const UNKNOWN: &str = "SSM command outcome requires reconciliation; do not resubmit";
const INVALID: &str = "invalid or unavailable durable SSM command";

/// One isolated transaction on aws_canonical_commands. Reads check exact
/// canonical encodings and size limits. Writes must affect exactly one row.
pub trait Journal {
    fn intent(&self, token: &str) -> Result<Option<Intent>>;
    fn read(&self, token: &str) -> Result<(Intent, Observed)>;
    fn insert_bounded(&mut self, initial: &Observed, limit: usize) -> Result<()>;
    fn update_if_current(&mut self, old: &Observed, next: &Observed) -> Result<()>;
}

pub trait Provider: Send + Sync + 'static {
    type Lease: Send + Sync;
    fn now_ms(&self) -> i64;
    /// Match the exact stored command, target and authorization fence.
    fn admitted(&self, ctx: &Context, intent: &Intent) -> Result<Self::Lease>;
    /// Revalidate the canonical plan, matching live issued lease and receipt.
    /// Return the same retained owner for the lifetime of the physical VM.
    fn target(
        &self,
        ctx: &Context,
        lease: &Self::Lease,
    ) -> impl Future<Output = Result<Arc<Owner>>> + Send;
    fn transaction<T>(
        &self,
        ctx: &Context,
        run: impl FnOnce(&mut dyn Journal) -> Result<T>,
    ) -> Result<T>;
}

fn unknown(i: &Intent, started_at: i64) -> Observed {
    Observed {
        intent: i.clone(),
        started_at,
        cleanup_required: true,
        ..Default::default()
    }
}

fn persist(p: &impl Provider, ctx: &Context, next: &Observed) -> Result<()> {
    let i = &next.intent;
    ensure!(next.valid_for(i), INVALID);
    p.transaction(ctx, |tx| {
        let (stored, old) = tx.read(&i.token)?;
        ensure!(stored == *i && old.allows_transition(next), UNKNOWN);
        if !old.terminal() {
            tx.update_if_current(&old, next)?;
            let (key, check) = tx.read(&i.token)?;
            ensure!(key == *i && check == *next, UNKNOWN);
        }
        Ok(())
    })
}

#[derive(Default)]
struct Registry {
    closed: bool,
    dispatches: BTreeMap<String, usize>,
    jobs: BTreeMap<String, Arc<Job>>,
}
struct Job {
    owner: Arc<Owner>,
    done: Completion,
}

type Completion = watch::Sender<Option<Result<(), String>>>;
struct Publish(Completion);
impl Publish {
    fn finish(self, result: Result<()>) {
        self.0
            .send_replace(Some(result.map_err(|e| format!("{e:#}"))));
    }
}
impl Drop for Publish {
    fn drop(&mut self) {
        self.0.send_if_modified(|v| {
            if v.is_none() {
                *v = Some(Err(UNKNOWN.into()));
                true
            } else {
                false
            }
        });
    }
}

pub struct Backend<P> {
    provider: Arc<P>,
    registry: Mutex<Registry>,
    calls: watch::Sender<usize>,
}

// Cancellation of a dispatch future must release both admission counts.
struct Call<'a, P> {
    backend: &'a Backend<P>,
    token: Option<&'a str>,
}
impl<P> Drop for Call<'_, P> {
    fn drop(&mut self) {
        if let Some(token) = self.token {
            let mut state = self.backend.registry.lock().unwrap();
            if let Some(count) = state.dispatches.get_mut(token) {
                *count -= 1;
                if *count == 0 {
                    state.dispatches.remove(token);
                }
            }
        }
        self.backend.calls.send_modify(|n| *n -= 1);
    }
}

impl<P: Provider> DurableBackend for Backend<P> {
    type Error = anyhow::Error;
    async fn dispatch(&self, ctx: &Context, i: &Intent) -> Result<()> {
        ctx.check().context(UNKNOWN)?;
        let runtime = tokio::runtime::Handle::try_current().context(UNKNOWN)?;
        {
            let state = self.registry.lock().unwrap();
            ensure!(!state.closed, UNKNOWN);
            self.calls.send_modify(|n| *n += 1);
        }
        let mut call = Call {
            backend: self,
            token: None,
        };
        let p = &self.provider;
        let lease = p.admitted(ctx, i)?;
        *self
            .registry
            .lock()
            .unwrap()
            .dispatches
            .entry(i.token.clone())
            .or_default() += 1;
        call.token = Some(&i.token);
        let fresh = p.transaction(ctx, |tx| {
            if let Some(existing) = tx.intent(&i.token)? {
                ensure!(existing == *i, INVALID);
                return Ok(false);
            }
            let initial = Observed {
                intent: i.clone(),
                ..Default::default()
            };
            tx.insert_bounded(&initial, 1024)?;
            let (stored, check) = tx.read(&i.token)?;
            ensure!(stored == *i && check == initial, UNKNOWN);
            Ok(true)
        })?;
        if !fresh {
            return Ok(());
        }
        let owner = p.target(ctx, &lease).await.context(UNKNOWN)?;
        owner.runtime.get_or_init(|| runtime.clone());
        let done = watch::channel(None).0;
        let mut state = self.registry.lock().unwrap();
        ensure!(!state.closed && !state.jobs.contains_key(&i.token), UNKNOWN);
        state.jobs.insert(
            i.token.clone(),
            Arc::new(Job {
                owner: owner.clone(),
                done: done.clone(),
            }),
        );
        let publish = Publish(done);
        let (p, i) = (p.clone(), i.clone());
        runtime.spawn(async move { publish.finish(worker::run(&*p, &owner, &i).await) });
        Ok(())
    }

    async fn observe(&self, ctx: &Context, i: &Intent) -> Result<Observed> {
        ctx.check().context(UNKNOWN)?;
        let (stored, o) = self.provider.transaction(ctx, |tx| tx.read(&i.token))?;
        ensure!(stored == *i && o.valid_for(i), UNKNOWN);
        if !o.terminal() {
            let state = self.registry.lock().unwrap();
            let lost = match state.jobs.get(&i.token) {
                Some(job) => matches!(&*job.done.borrow(), Some(Err(_))),
                None => !state.dispatches.contains_key(&i.token),
            };
            if lost {
                return Ok(unknown(i, o.started_at));
            }
        }
        Ok(o)
    }
}

impl<P: Provider> Backend<P> {
    pub fn new(provider: Arc<P>) -> Self {
        Self {
            provider,
            registry: Mutex::default(),
            calls: watch::channel(0).0,
        }
    }
    pub fn provider(&self) -> &P {
        &self.provider
    }
    fn jobs(&self) -> Vec<Arc<Job>> {
        self.registry
            .lock()
            .unwrap()
            .jobs
            .values()
            .cloned()
            .collect()
    }

    #[cfg(test)]
    async fn jobs_done(&self, ctx: &Context) -> Result<()> {
        let jobs = self.jobs();
        wait(ctx, jobs.iter().map(|job| &job.done)).await
    }

    pub async fn shutdown(&self, ctx: &Context) -> Result<()> {
        self.registry.lock().unwrap().closed = true;
        let mut calls = self.calls.subscribe();
        tokio::select! {
            _=ctx.cancelled()=>ctx.check()?,
            result=calls.wait_for(|n|*n==0)=>{result?;}
        }
        let jobs = self.jobs();
        for job in &jobs {
            job.owner.request_seal();
        }
        wait(
            ctx,
            jobs.iter()
                .map(|job| &job.owner.closed)
                .chain(jobs.iter().map(|job| &job.done)),
        )
        .await
    }
}

async fn wait<'a>(ctx: &Context, events: impl Iterator<Item = &'a Completion>) -> Result<()> {
    let mut errors = Vec::new();
    for event in events {
        let mut rx = event.subscribe();
        tokio::select! {
            _=ctx.cancelled()=>{if let Err(e)=ctx.check(){errors.push(e.to_string());} break;}
            result=rx.wait_for(Option::is_some)=>{
                if let Some(Err(error))=&*result?{errors.push(error.clone());}
            }
        }
    }
    ensure!(errors.is_empty(), "{}", errors.join("\n"));
    Ok(())
}
