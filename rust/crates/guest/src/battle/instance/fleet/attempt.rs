use super::*;

/// Keep launch accounting alive independently of the caller. A cancelled
/// waiter does not establish that a late launch has no receipt.
struct Ticket<M: Machine> {
    fleet: Arc<Fleet<M>>,
    entry: Arc<Entry<M>>,
}
impl<M: Machine> Drop for Ticket<M> {
    fn drop(&mut self) {
        self.entry.done.send_replace(true);
        self.fleet.launches.send_modify(|count| *count -= 1);
    }
}

#[must_use]
pub struct Attempt<M: Machine> {
    ticket: Arc<Ticket<M>>,
    reserved: bool,
    started: bool,
    launched: bool,
    complete: bool,
    runtime: Option<tokio::runtime::Handle>,
}

struct Interrupted<M: Machine> {
    ticket: Arc<Ticket<M>>,
    ctx: Context,
    armed: bool,
}
impl<M: Machine> Drop for Interrupted<M> {
    fn drop(&mut self) {
        if self.armed {
            self.ticket.entry.stop();
            self.ctx.cancel();
        }
    }
}

impl<M: Machine> Attempt<M> {
    pub(super) fn new(fleet: Arc<Fleet<M>>, plan: Plan) -> Self {
        let entry = Arc::new(Entry {
            journal: fleet.journal.clone(),
            plan: Arc::new(plan),
            state: Mutex::new(Resources {
                sealed: false,
                machine: None,
                receipt: None,
                active: false,
            }),
            done: watch::channel(false).0,
        });
        Self {
            ticket: Arc::new(Ticket { fleet, entry }),
            reserved: false,
            started: false,
            launched: false,
            complete: false,
            runtime: tokio::runtime::Handle::try_current().ok(),
        }
    }
    pub fn plan(&self) -> &Plan {
        &self.ticket.entry.plan
    }
    pub fn receipt(&self) -> Option<Arc<M::Receipt>> {
        self.ticket.entry.state.lock().unwrap().receipt.clone()
    }

    /// Invoke only after the single-row INSERT succeeds. Keep the tombstone
    /// even if shutdown closed admission while SQL was in flight.
    pub fn reserve(&mut self) -> Result<()> {
        let mut state = self.ticket.fleet.state.lock().unwrap();
        let id = self.plan().data().instance_id.clone();
        ensure!(!state.retained.contains_key(&id), LEASE);
        state.retained.insert(id, self.ticket.entry.clone());
        self.reserved = true;
        if state.shutting || self.ticket.fleet.lifetime.is_cancelled() {
            drop(state);
            self.ticket.entry.stop();
            bail!(PENDING)
        }
        Ok(())
    }
    pub fn install(&mut self, machine: Arc<M>) -> Result<()> {
        ensure!(self.reserved, LEASE);
        let mut resources = self.ticket.entry.state.lock().unwrap();
        ensure!(resources.machine.is_none(), LEASE);
        resources.machine = Some(machine);
        if resources.sealed || !self.ticket.fleet.configured() {
            drop(resources);
            self.ticket.entry.stop();
            bail!(PENDING)
        }
        Ok(())
    }
    /// The worker retains partial ownership on errors. Dropping this future
    /// cancels the launch context and fences the NIC before returning control.
    pub async fn launch(&mut self, ctx: &Context) -> Result<Arc<M::Receipt>> {
        ensure!(self.reserved && !self.started, LEASE);
        let runtime = tokio::runtime::Handle::try_current().context(LEASE)?;
        let ticket = self.ticket.clone();
        let machine = {
            let state = ticket.entry.state.lock().unwrap();
            ensure!(!state.sealed, PENDING);
            state.machine.clone().context(LEASE)?
        };
        self.runtime = Some(runtime.clone());
        self.started = true;
        let call = ctx.scoped();
        let mut guard = Interrupted {
            ticket: ticket.clone(),
            ctx: call.clone(),
            armed: true,
        };
        ensure!(!ctx.is_cancelled() && ticket.fleet.configured(), PENDING);
        let result = runtime
            .spawn(async move {
                let outcome = machine
                    .launch(&call, &ticket.fleet.lifetime, &ticket.entry.plan)
                    .await;
                let sealed = {
                    let mut state = ticket.entry.state.lock().unwrap();
                    state.receipt = outcome.receipt.clone();
                    state.sealed
                };
                if outcome.result.is_err()
                    || sealed
                    || call.is_cancelled()
                    || !ticket.fleet.configured()
                    || !outcome.receipt.as_ref().is_some_and(|r| r.ready())
                {
                    if let Some(r) = ticket.entry.stop() {
                        let _ = r.seal(&call).await;
                    }
                    outcome.result?;
                    bail!(PENDING)
                }
                outcome.receipt.context(PENDING)
            })
            .await??;
        ensure!(
            !ctx.is_cancelled() && self.ticket.fleet.configured() && result.ready(),
            PENDING
        );
        ensure!(!self.ticket.entry.state.lock().unwrap().sealed, PENDING);
        guard.armed = false;
        self.launched = true;
        Ok(result)
    }

    /// After a failed launch, OnReady or ready UPDATE, retain the reservation
    /// and synchronously observe any sealing error. Cleanup remains separate.
    pub async fn abort(mut self, ctx: &Context) -> Result<()> {
        ensure!(self.reserved, LEASE);
        let result = self.ticket.entry.seal(ctx, false).await;
        self.complete = true;
        result
    }

    /// Invoke after OnReady and exactly one successful guarded ready UPDATE.
    pub fn finish(mut self) -> Result<Arc<M::Receipt>> {
        self.publish()
    }
    pub async fn finish_or_abort(mut self, ctx: &Context) -> Result<Arc<M::Receipt>> {
        // The ready UPDATE already committed. A late caller cancellation
        // cannot undo publication. Fleet shutdown or receipt loss still can.
        let result = self.publish();
        if result.is_err() {
            let _ = self.abort(ctx).await;
        }
        result
    }
    fn publish(&mut self) -> Result<Arc<M::Receipt>> {
        ensure!(self.launched && self.ticket.fleet.configured(), PENDING);
        let receipt = self.receipt().context(PENDING)?;
        ensure!(receipt.ready(), PENDING);
        let mut state = self.ticket.entry.state.lock().unwrap();
        ensure!(!state.sealed, PENDING);
        state.active = true;
        self.complete = true;
        Ok(receipt)
    }
}
impl<M: Machine> Drop for Attempt<M> {
    fn drop(&mut self) {
        if !self.complete && self.reserved {
            self.ticket.entry.stop();
            // Drop cannot await. Keep launch accounting open until the
            // fallback seal finishes, even when finish rejected a late race.
            // If no runtime exists the retained entry still requires cleanup.
            if let Some(runtime) = &self.runtime {
                let ticket = self.ticket.clone();
                runtime.spawn(async move {
                    let _ = ticket.entry.seal(&ticket.fleet.lifetime, false).await;
                });
            }
        }
    }
}
