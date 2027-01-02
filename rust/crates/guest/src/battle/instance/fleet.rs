//! DB-free lifetime boundary for a pinned set of machines. The AWS adapter
//! reserves the SQL row between begin and reserve, and commits the guarded
//! ready transition between launch and finish. Never hold SQL across VM work.
mod attempt;
mod machine;
#[cfg(test)]
mod tests;
use super::{Images, LEASE, Plan};
use crate::{
    battle::capabilities::registry::Source, lease, probe::passive::MAX_PASSIVE_LIFETIME,
    qga::Context,
};
use anyhow::{Context as _, Result, bail, ensure};
pub use attempt::Attempt;
pub use machine::{LaunchResult, Machine, Target};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex},
};
use tokio::{sync::watch, time::Instant};

const PENDING: &str = "guest attachment is sealed or requires reconciliation";

pub type Journal = dyn Fn(&Context, &Plan) -> Result<()> + Send + Sync;
pub struct Fleet<M: Machine> {
    journal: Arc<Journal>,
    images: Images,
    lifetime: Context,
    state: Mutex<State<M>>,
    launches: watch::Sender<usize>,
}
struct State<M: Machine> {
    shutting: bool,
    retained: BTreeMap<String, Arc<Entry<M>>>,
}
struct Entry<M: Machine> {
    journal: Arc<Journal>,
    plan: Arc<Plan>,
    state: Mutex<Resources<M>>,
    done: watch::Sender<bool>,
}
struct Resources<M: Machine> {
    sealed: bool,
    machine: Option<Arc<M>>,
    receipt: Option<Arc<M::Receipt>>,
    active: bool,
}

impl<M: Machine> Entry<M> {
    fn available(&self) -> Result<Arc<M::Receipt>> {
        let receipt = {
            let state = self.state.lock().unwrap();
            ensure!(!state.sealed && state.active, PENDING);
            state.receipt.clone().context(PENDING)?
        };
        ensure!(receipt.ready(), PENDING);
        Ok(receipt)
    }
    // Fence synchronously, even when a launch future is dropped. No backend
    // callback or wait is performed with a fleet or resource lock held.
    fn stop(&self) -> Option<Arc<M::Receipt>> {
        let (machine, receipt) = {
            let mut state = self.state.lock().unwrap();
            state.sealed = true;
            (state.machine.clone(), state.receipt.clone())
        };
        if let Some(m) = machine {
            m.seal_nic();
        }
        receipt
    }
    async fn seal(&self, ctx: &Context, shutdown: bool) -> Result<()> {
        let receipt = self.stop();
        let journal = (self.journal)(ctx, &self.plan);
        // Shutdown ignores joined errors containing the pending marker
        // (no receipt yet). The second pass still attempts every join.
        let failure = match receipt {
            None if shutdown => return Ok(()),
            None => PENDING,
            Some(r) if r.seal(ctx).await => return journal,
            Some(_) => "guest receipt seal failed",
        };
        if let Err(error) = journal {
            bail!("{error}\n{failure}");
        }
        bail!(failure)
    }
    async fn wait_cleanup(&self, ctx: &Context) -> Result<()> {
        let _ = self.seal(ctx, false).await;
        wait(ctx, &self.done, |done| *done).await?;
        let (machine, receipt) = {
            let state = self.state.lock().unwrap();
            (state.machine.clone(), state.receipt.clone())
        };
        // The machine owns process reconciliation even if startup returned
        // no receipt, and handles the separate CloudShell cleanup path.
        if let Some(m) = machine {
            m.wait_cleanup(ctx, receipt.as_deref()).await?;
        }
        // The end is final. Its stack may now remove the records that the
        // proof needs, so nobody may ask for the proof again.
        let mut state = self.state.lock().unwrap();
        (state.machine, state.receipt) = (None, None);
        Ok(())
    }
}
async fn wait<T>(
    ctx: &Context,
    signal: &watch::Sender<T>,
    ready: impl Fn(&T) -> bool,
) -> Result<()> {
    let mut rx = signal.subscribe();
    tokio::select! {
        biased;
        _=ctx.cancelled()=>ctx.check().map_err(Into::into),
        observed=rx.wait_for(ready)=>{ensure!(observed.is_ok(),PENDING);Ok(())},
    }
}
impl<M: Machine> Fleet<M> {
    pub fn new(images: Images, lifetime: Context) -> Result<Arc<Self>> {
        Self::with_journal(images, lifetime, Arc::new(|_, _| Ok(())))
    }
    pub fn with_journal(
        images: Images,
        lifetime: Context,
        journal: Arc<Journal>,
    ) -> Result<Arc<Self>> {
        let deadline = lifetime.deadline().context(LEASE)?;
        ensure!(
            !images.aliases.is_empty()
                && !lifetime.is_cancelled()
                && deadline <= Instant::now() + MAX_PASSIVE_LIFETIME,
            LEASE
        );
        Ok(Arc::new(Self {
            journal,
            images,
            lifetime,
            state: Mutex::new(State {
                shutting: false,
                retained: BTreeMap::new(),
            }),
            launches: watch::channel(0).0,
        }))
    }
    pub fn images(&self) -> &Images {
        &self.images
    }
    pub fn configured(&self) -> bool {
        !self.state.lock().unwrap().shutting && !self.lifetime.is_cancelled()
    }
    pub fn reserved(&self, instance: &str) -> bool {
        self.state.lock().unwrap().retained.contains_key(instance)
    }
    pub fn begin(self: &Arc<Self>, plan: Plan) -> Result<Attempt<M>> {
        ensure!(plan.belongs_to(&self.images), LEASE);
        let state = self.state.lock().unwrap();
        ensure!(!state.shutting && !self.lifetime.is_cancelled(), LEASE);
        self.launches.send_modify(|count| *count += 1);
        Ok(Attempt::new(self.clone(), plan))
    }
    fn entry(&self, region: &str, stack: Option<&str>, instance: &str) -> Result<Arc<Entry<M>>> {
        let state = self.state.lock().unwrap();
        let entry = state.retained.get(instance).context(PENDING)?;
        let data = entry.plan.data();
        ensure!(
            data.region == region && stack.is_none_or(|s| s == data.stack_id),
            PENDING
        );
        Ok(entry.clone())
    }
    pub fn target(&self, region: &str, instance: &str) -> Result<Target<M>> {
        ensure!(self.configured(), PENDING);
        let entry = self.entry(region, None, instance)?;
        entry.available()?;
        Ok(Target {
            entry,
            lifetime: self.lifetime.clone(),
        })
    }
    pub async fn seal(
        &self,
        ctx: &Context,
        region: &str,
        stack: &str,
        instance: &str,
    ) -> Result<()> {
        self.entry(region, Some(stack), instance)?
            .seal(ctx, false)
            .await
    }
    pub async fn wait_cleanup(
        &self,
        ctx: &Context,
        region: &str,
        stack: &str,
        instance: &str,
    ) -> Result<()> {
        self.entry(region, Some(stack), instance)?
            .wait_cleanup(ctx)
            .await
    }
    /// Ends the reservation of a machine whose cleanup is complete. An ID that
    /// is used again would not be noticed, so only random IDs may come here.
    pub fn forget(&self, region: &str, stack: &str, instance: &str) -> Result<()> {
        let entry = self.entry(region, Some(stack), instance)?;
        {
            let state = entry.state.lock().unwrap();
            ensure!(
                *entry.done.borrow() && state.sealed && state.machine.is_none(),
                PENDING
            );
        }
        self.state.lock().unwrap().retained.remove(instance);
        Ok(())
    }
    /// Never certify shutdown from an early snapshot. An insert may already
    /// be in flight when we close admission. Re-snapshot after all attempts.
    pub async fn shutdown(&self, ctx: &Context) -> Result<()> {
        let entries = {
            let mut state = self.state.lock().unwrap();
            state.shutting = true;
            state.retained.values().cloned().collect::<Vec<_>>()
        };
        let mut failures = Vec::new();
        for entry in entries {
            if let Err(e) = entry.seal(ctx, true).await {
                failures.push(e.to_string());
            }
        }
        if let Err(error) = wait(ctx, &self.launches, |n| *n == 0).await {
            failures.push(error.to_string());
            bail!("{}", failures.join("\n"));
        }
        let entries = self
            .state
            .lock()
            .unwrap()
            .retained
            .values()
            .cloned()
            .collect::<Vec<_>>();
        for entry in entries {
            if let Err(error) = entry.wait_cleanup(ctx).await {
                failures.push(error.to_string());
            }
        }
        ensure!(failures.is_empty(), "{}", failures.join("\n"));
        Ok(())
    }
}
