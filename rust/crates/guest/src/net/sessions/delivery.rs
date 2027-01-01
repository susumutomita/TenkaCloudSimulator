use super::*;
use tokio::sync::oneshot;

// RAII includes dropped futures and a callback unwinding in this task. A
// transmit abandoned after admission is never a signal to retry delivery.
enum Work<'a> {
    Read(&'a TcpProbeSession),
    Send {
        session: &'a TcpProbeSession,
        call: Context,
        returned: bool,
    },
}
impl Drop for Work<'_> {
    fn drop(&mut self) {
        let (s, write, abandoned) = match self {
            Work::Read(s) => (*s, false, false),
            Work::Send {
                session,
                call,
                returned,
            } => {
                call.cancel();
                (*session, true, !*returned)
            }
        };
        let mut registry = s.registry.state.lock().unwrap();
        if abandoned {
            registry.close();
        }
        if write {
            registry.sending = false;
        }
        if let Some(r) = registry.record(&s.lease) {
            if !write {
                r.reading = false;
            }
            r.inflight -= 1;
            registry.retire(&s.lease);
        }
    }
}

// If a caller drops transmit, the detached cancellation watcher must
// still retire its own work before the registry can report a drain.
struct Watcher(TcpProbeSession);
impl Drop for Watcher {
    fn drop(&mut self) {
        let s = &self.0;
        let mut gate = s.registry.state.lock().unwrap();
        if let Some(record) = gate.record(&s.lease) {
            record.inflight -= 1;
            gate.retire(&s.lease);
        }
    }
}

impl TcpProbeSession {
    /// Only one read per session may wait. Check admission again on every
    /// dequeue, so revocation cannot expose bytes still in the private queue.
    pub async fn read_frame(&self, ctx: &Context) -> Result<Vec<u8>> {
        check(ctx)?;
        {
            let mut gate = self.registry.state.lock().unwrap();
            let r = gate.admitted(&self.lease)?;
            if r.reading {
                return Err(ProbeError::Busy);
            }
            r.reading = true;
            r.inflight += 1;
        }
        let _read = Work::Read(self);
        loop {
            {
                let mut gate = self.registry.state.lock().unwrap();
                let r = gate.admitted(&self.lease)?;
                check(ctx)?;
                if let Some(data) = r.incoming.pop_front() {
                    return Ok(data);
                }
            }
            tokio::select! {
                _=ctx.cancelled()=>check(ctx)?,
                _=self.lifetime().cancelled()=>return Err(ProbeError::Closed.interrupted(self.lifetime())),
                _=self.lease.ready.notified()=>{},
            }
        }
    }

    /// Deliver one owned frame to the trusted in-memory callback. The callback
    /// must independently verify physical authority and return only after all
    /// its work drains. Cancellation revokes admission but never fakes a join.
    pub async fn transmit<F, Fut>(&self, ctx: &Context, frame: &[u8], deliver: F) -> Result<()>
    where
        F: FnOnce(Context, Vec<u8>) -> Fut,
        Fut: Future<Output = Result<()>>,
    {
        check(ctx)?;
        self.registry
            .state
            .lock()
            .unwrap()
            .outbound(&self.lease, frame)?;
        let call = ctx.child(self.lease.life.deadline);
        let mut work = Work::Send {
            session: self,
            call: call.clone(),
            returned: false,
        };
        let owned = frame.to_vec();
        let (stop, retired) = oneshot::channel();
        let reservation = Watcher(self.clone());
        let observed = call.clone();
        let join = tokio::spawn(async move {
            let guard = reservation;
            let watcher = &guard.0;
            tokio::select! {
                biased;
                _=retired=>return,
                _=observed.cancelled()=>{},
                _=watcher.lifetime().cancelled()=>{},
            }
            observed.cancel();
            watcher.registry.revoke();
        });
        let admission = check(&call).and_then(|_| {
            self.registry
                .state
                .lock()
                .unwrap()
                .admitted(&self.lease)
                .map(|_| ())
        });
        let called = admission.is_ok();
        let result = match admission {
            Ok(()) => deliver(call.clone(), owned).await,
            Err(e) => Err(e),
        };
        let _ = stop.send(());
        if join.await.is_err() {
            return Err(ProbeError::Delivery);
        }
        let mut gate = self.registry.state.lock().unwrap();
        let late = gate.admitted(&self.lease).map(|_| ());
        let outcome = [result, check(&call), check(ctx), late]
            .into_iter()
            .filter_map(Result::err)
            .reduce(ProbeError::join)
            .map_or(Ok(()), Err);
        if outcome.is_err() {
            if called {
                gate.close();
            } else if let Some(r) = gate.record(&self.lease) {
                r.close();
            }
        }
        if let Work::Send { returned, .. } = &mut work {
            *returned = true;
        }
        outcome
    }
}
