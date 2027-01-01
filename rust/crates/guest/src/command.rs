//! Observes one command at a time through an exclusively owned, authorized
//! QGA channel. A closed channel never establishes that the guest stopped.
//! The lifecycle owner must service every cleanup obligation before reuse.
mod durable;
mod error;
mod lifecycle;
#[cfg(test)]
mod tests;

use crate::qga;
pub use durable::{DurableBackend, DurableIntent, DurableObservation, DurableState};
pub use error::Error;
use lifecycle::{Job, Poll};
use std::{
    sync::{Arc, Mutex, Weak},
    time::Duration,
};
use tokio::{
    sync::oneshot,
    time::{Instant, timeout_at},
};

pub const MAX_EXECUTION_TIMEOUT: Duration = Duration::from_secs(3600);
pub const MIN_POLL_INTERVAL: Duration = Duration::from_millis(100);
pub const MAX_POLLS: usize = 1024;

/// How long to wait with the next poll of a command that has run this long. A
/// short command is seen at once, and the polls last for the longest one.
pub(crate) fn pause(ran: Duration) -> Duration {
    (ran / 100).max(MIN_POLL_INTERVAL)
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum State {
    Starting,
    Accepted,
    Exited,
    Rejected,
    OutputUnavailable,
    Uncertain,
}
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Reason {
    None,
    DeadlineExpired,
    CancellationRequested,
    ControlLost,
    DriverClosed,
    PollBudgetExhausted,
}

/// Accepted is only acknowledgement. An unavailable result means that QGA
/// observed exit with truncated output, without a recoverable exit status.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Snapshot {
    pub state: State,
    pub deadline: Instant,
    pub result: qga::Status,
    pub cleanup_required: bool,
    pub reason: Reason,
    pub polls: usize,
}

/// Once admitted, a failure still returns the observation and a usable handle.
/// An outer Err indicates that no command or handle was admitted.
#[derive(Debug)]
#[must_use]
pub struct Observation {
    pub snapshot: Snapshot,
    pub error: Option<Error>,
}

type Shared = Arc<Mutex<Job>>;

/// Process-local observation handle. It cannot be used by another driver or
/// reconstructed from a PID, even if the agent later recycles that PID.
#[derive(Clone)]
pub struct Handle {
    owner: Weak<Core>,
    job: Shared,
}

#[derive(Default)]
struct Gate {
    closed: bool,
    // Retiring the job drops the sender and disarms the deadline.
    active: Option<(Shared, oneshot::Sender<()>)>,
}

struct Core {
    client: qga::Client,
    gate: Mutex<Gate>,
}

impl Core {
    // Always lock the gate before the job. No locks cross an await. A late
    // timer or a terminal handle cannot affect the current command.
    fn transition<T>(&self, job: &Shared, step: impl FnOnce(&mut Job) -> T) -> (T, bool) {
        let mut gate = self.gate.lock().unwrap();
        let mut record = job.lock().unwrap();
        let result = step(&mut record);
        let mut close = false;
        if gate
            .active
            .as_ref()
            .is_some_and(|(j, _)| Arc::ptr_eq(j, job))
        {
            if record.quarantined() {
                close = !gate.closed;
                gate.closed = true;
            }
            if !matches!(record.snapshot.state, State::Starting | State::Accepted) {
                gate.active = None;
            }
        }
        (result, close)
    }
    async fn apply<T>(&self, job: &Shared, step: impl FnOnce(&mut Job) -> T) -> T {
        let (result, close) = self.transition(job, step);
        if close {
            let _ = self.client.close().await;
        }
        result
    }
}

// Dropping a future in flight loses the RPC's classification. Quarantine
// conservatively instead of leaving the slot occupied or permitting retry.
struct InFlight<'a> {
    core: &'a Arc<Core>,
    job: &'a Shared,
    armed: bool,
}
impl Drop for InFlight<'_> {
    fn drop(&mut self) {
        if self.armed {
            let (_, close) = self
                .core
                .transition(self.job, |job| job.uncertain(Reason::ControlLost));
            if close && let Ok(runtime) = tokio::runtime::Handle::try_current() {
                let core = self.core.clone();
                runtime.spawn(async move {
                    let _ = core.client.close().await;
                });
            }
        }
    }
}

pub struct Driver(Arc<Core>);

impl Driver {
    pub fn new(client: qga::Client) -> Self {
        Self(Arc::new(Core {
            client,
            gate: Mutex::default(),
        }))
    }

    fn check(&self, h: &Handle) -> Result<(), Error> {
        if h.owner.ptr_eq(&Arc::downgrade(&self.0)) {
            Ok(())
        } else {
            Err(Error::InvalidHandle)
        }
    }

    /// Dispatch exactly once. The observation deadline starts before the RPC
    /// and remains live independently of the initiating HTTP request.
    pub async fn start(
        &self,
        ctx: &qga::Context,
        command: &qga::Command,
        timeout: Duration,
    ) -> Result<(Handle, Observation), Error> {
        if timeout.is_zero() || timeout > MAX_EXECUTION_TIMEOUT {
            return Err(Error::InvalidTimeout);
        }
        ctx.check().map_err(Error::Client)?;
        let (send, retired) = oneshot::channel();
        let (job, deadline) = {
            let mut gate = self.0.gate.lock().unwrap();
            if gate.closed {
                return Err(Error::Closed);
            }
            if gate.active.is_some() {
                return Err(Error::Busy);
            }
            let deadline = Instant::now() + timeout;
            let job = Arc::new(Mutex::new(Job::new(deadline)));
            gate.active = Some((job.clone(), send));
            (job, deadline)
        };
        let h = Handle {
            owner: Arc::downgrade(&self.0),
            job,
        };
        let timer = h.clone();
        tokio::spawn(async move {
            if timeout_at(deadline, retired).await.is_err()
                && let Some(core) = timer.owner.upgrade()
            {
                core.apply(&timer.job, |job| job.cancel(Reason::DeadlineExpired))
                    .await;
            }
        });
        let mut guard = InFlight {
            core: &self.0,
            job: &h.job,
            armed: true,
        };
        let result = self
            .0
            .client
            .start_command(&ctx.child(deadline), command)
            .await;
        guard.armed = false;
        drop(guard);
        let out = self
            .0
            .apply(&h.job, |j| j.started(Instant::now(), result))
            .await;
        Ok((h, out))
    }

    pub fn inspect(&self, h: &Handle) -> Result<Snapshot, Error> {
        self.check(h)?;
        Ok(h.job.lock().unwrap().snapshot.clone())
    }
    pub async fn poll(&self, ctx: &qga::Context, h: &Handle) -> Result<Observation, Error> {
        self.check(h)?;
        if let Err(e) = ctx.check() {
            return Ok(h.job.lock().unwrap().observe(Some(Error::Client(e))));
        }
        let (handle, deadline) = match self.0.apply(&h.job, |j| j.begin_poll(Instant::now())).await
        {
            Poll::Return(out) => return Ok(out),
            Poll::Call(handle, deadline) => (handle, deadline),
        };
        let mut guard = InFlight {
            core: &self.0,
            job: &h.job,
            armed: true,
        };
        let result = self
            .0
            .client
            .command_status(&ctx.child(deadline), &handle)
            .await;
        guard.armed = false;
        Ok(self
            .0
            .apply(&h.job, |j| j.polled(Instant::now(), result))
            .await)
    }

    /// Abandon observation only. No signal is sent to the guest.
    pub async fn request_cancellation(&self, h: &Handle) -> Result<Observation, Error> {
        self.check(h)?;
        Ok(self
            .0
            .apply(&h.job, |j| {
                j.cancel(Reason::CancellationRequested);
                j.observe(j.snapshot.cleanup_required.then(|| Error::cleanup(None)))
            })
            .await)
    }

    pub async fn close(&self) -> Result<(), Error> {
        {
            let mut gate = self.0.gate.lock().unwrap();
            gate.closed = true;
            if let Some((job, _)) = gate.active.take() {
                job.lock().unwrap().cancel(Reason::DriverClosed);
            }
        }
        self.0.client.close().await.map_err(Error::Client)
    }
}
