use super::*;
const START: Duration = Duration::from_secs(5 * 60);
const STOP: Duration = Duration::from_secs(30);

impl CloudShell {
    pub(super) fn start(&self, visit: &Visit) -> Result<Arc<Environment>> {
        let runtime = tokio::runtime::Handle::try_current().map_err(|_| Error::NotRunning)?;
        let now = Instant::now();
        let mut state = State {
            status: CREATING,
            reason: "",
            used: now,
            machine: None,
            terminal: None,
            grants: Vec::new(),
        };
        state.sign(visit);
        let env = Arc::new(Environment {
            id: visit.id.clone(),
            region: visit.region.clone(),
            lifetime: self
                .lifetime
                .child(now + session::MAX_LIFETIME - Duration::from_secs(60)),
            opening: tokio::sync::Mutex::new(()),
            state: Mutex::new(state),
            done: watch::channel(false).0,
        });
        runtime.spawn(env.clone().run(
            self.lifetime.clone(),
            self.machines.clone(),
            Completion(env.done.clone()),
        ));
        Ok(env)
    }

    fn close(&self) -> Option<Arc<Environment>> {
        let mut slot = self.slot.lock().unwrap();
        slot.closed = true;
        let env = slot.current.clone()?;
        let mut s = env.state.lock().unwrap();
        if !s.gone() {
            s.stop(&env.lifetime, "ended");
        }
        drop(s);
        Some(env)
    }

    pub async fn shutdown(&self, ctx: &Context) -> Result<()> {
        let Some(env) = self.close() else {
            return Ok(());
        };
        let mut done = env.done.subscribe();
        tokio::select! {
            _ = done.wait_for(|b| *b) => {},
            _ = ctx.cancelled() => {},
        }
        if !env.state.lock().unwrap().gone() {
            return Err(anyhow::anyhow!("the machine of CloudShell did not stop").into());
        }
        Ok(())
    }
}
impl Drop for CloudShell {
    fn drop(&mut self) {
        self.close();
    }
}

// A cancelled worker still wakes shutdown. Only the final state proves cleanup.
struct Completion(watch::Sender<bool>);
impl Drop for Completion {
    fn drop(&mut self) {
        self.0.send_replace(true);
    }
}
impl Environment {
    async fn run(self: Arc<Self>, parent: Context, machines: Arc<dyn Machines>, _done: Completion) {
        let startup = self.lifetime.child(Instant::now() + START);
        let (machine, error) = machines
            .launch(&startup, &self.region, Role(Arc::downgrade(&self)))
            .await;
        startup.cancel();
        let mut outcome = SUSPENDED;
        if let Some(device) = machine.as_ref().filter(|_| error.is_none()) {
            {
                let mut state = self.state.lock().unwrap();
                state.machine = Some(device.clone());
                if state.status == CREATING {
                    state.status = RUNNING;
                    state.used = Instant::now();
                }
            }
            self.watch(device.as_ref()).await;
        } else if !self.lifetime.is_cancelled() {
            outcome = FAILED;
        }
        let reason = if outcome == FAILED { "failed" } else { "ended" };
        self.state.lock().unwrap().stop(&self.lifetime, reason);
        if let Some(device) = machine {
            loop {
                let stop = Context::until(Instant::now() + STOP);
                let stopped = device.stop(&stop).await;
                stop.cancel();
                if stopped.is_ok() {
                    break;
                }
                tokio::select! {
                    _ = tokio::time::sleep(RETRY) => {},
                    _ = parent.cancelled() => return,
                }
            }
        }
        let mut state = self.state.lock().unwrap();
        state.status = outcome;
        state.machine = None;
        state.terminal = None;
    }
    async fn watch(&self, device: &dyn Machine) {
        loop {
            let end = {
                let mut state = self.state.lock().unwrap();
                let until = state.used + IDLE;
                if until <= Instant::now() {
                    state.stop(&self.lifetime, "idle");
                    return;
                }
                until
            };
            tokio::select! {
                _ = self.lifetime.cancelled() => return,
                _ = device.ended().cancelled() => return,
                _ = tokio::time::sleep_until(end) => {},
            }
        }
    }
}
