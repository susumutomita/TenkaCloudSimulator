//! What the services share that go on working after their answer: the sign that
//! there is work, the stop of one run and the steps of the worker.
use crate::front::{Fault, Result};
use rusqlite::{Connection, Transaction};
use std::{
    cell::Cell,
    collections::BTreeMap,
    sync::{
        Arc, Condvar, Mutex,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};
use tenka_sim_core::Host;

/// Wakes the worker of a service. It keeps a count, so that no worker of the
/// process misses a sign that another one has seen.
pub struct Bell(Mutex<u64>, Condvar);

impl Bell {
    pub const fn new() -> Self {
        Self(Mutex::new(0), Condvar::new())
    }
    pub fn ring(&self) {
        *self.0.lock().unwrap_or_else(|e| e.into_inner()) += 1;
        self.1.notify_all();
    }
    /// Waits for a sign after the one in seen, at most for the given time.
    fn wait(&self, seen: &mut u64, most: Duration) -> bool {
        let count = self.0.lock().unwrap_or_else(|e| e.into_inner());
        let (count, _) = self
            .1
            .wait_timeout_while(count, most, |count| *count == *seen)
            .unwrap_or_else(|e| e.into_inner());
        std::mem::replace(seen, *count) != *count
    }
}
impl Default for Bell {
    fn default() -> Self {
        Self::new()
    }
}

/// The runs that go on now, by an ID that no two runs of the process share.
pub struct Runs(Mutex<BTreeMap<String, Arc<AtomicBool>>>);

impl Runs {
    pub const fn new() -> Self {
        Self(Mutex::new(BTreeMap::new()))
    }
    fn all(&self) -> std::sync::MutexGuard<'_, BTreeMap<String, Arc<AtomicBool>>> {
        self.0.lock().unwrap_or_else(|e| e.into_inner())
    }
    /// A run that stop can end until the returned value is dropped.
    pub fn begin(&self, id: &str) -> Run<'_> {
        let stop = Arc::new(AtomicBool::new(false));
        self.all().insert(id.into(), stop.clone());
        Run {
            runs: self,
            id: id.into(),
            stop,
        }
    }
    pub fn stop(&self, id: &str) {
        if let Some(stop) = self.all().get(id) {
            stop.store(true, Ordering::Release);
        }
    }
}
impl Default for Runs {
    fn default() -> Self {
        Self::new()
    }
}

pub struct Run<'a> {
    runs: &'a Runs,
    id: String,
    pub stop: Arc<AtomicBool>,
}
impl Run<'_> {
    pub fn stopped(&self) -> bool {
        self.stop.load(Ordering::Acquire)
    }
}
impl Drop for Run<'_> {
    fn drop(&mut self) {
        self.runs.all().remove(&self.id);
    }
}

/// What a worker may use. It holds no lock on the state between its steps.
pub struct Work<'a> {
    pub db: &'a Mutex<Connection>,
    pub host: &'a (dyn Host + Sync),
    /// Whether the process is ending.
    pub closing: &'a (dyn Fn() -> bool + Sync),
    /// The contained interpreter, None when it cannot start.
    #[cfg(feature = "python")]
    pub python: &'a (dyn Fn() -> Option<&'a tenka_sim_python::Native> + Sync),
}

/// What an answer may use that runs code of the user. It holds no lock on the
/// state while the code runs.
pub struct Call<'a> {
    pub db: &'a Mutex<Connection>,
    pub host: &'a dyn Host,
    /// The contained interpreter, None when it cannot start.
    #[cfg(feature = "python")]
    pub python: &'a dyn Fn() -> Option<&'a tenka_sim_python::Native>,
}

impl<'a> From<&Work<'a>> for Call<'a> {
    fn from(work: &Work<'a>) -> Self {
        Self {
            db: work.db,
            host: work.host,
            #[cfg(feature = "python")]
            python: work.python,
        }
    }
}

thread_local! {
    /// Whether the worker of this thread has taken a step since its start.
    static GOES: Cell<bool> = const { Cell::new(false) };
}

impl Work<'_> {
    /// Whether no step of this run of the worker has succeeded yet. Then it can
    /// look after what the last stop of the program left behind.
    pub fn begins(&self) -> bool {
        !GOES.get()
    }

    pub fn transact<T>(&self, work: impl FnOnce(&Transaction<'_>) -> Result<T>) -> Result<T> {
        transact(self.db, work)
    }
}

pub fn transact<T>(
    db: &Mutex<Connection>,
    work: impl FnOnce(&Transaction<'_>) -> Result<T>,
) -> Result<T> {
    let mut db = db.lock().map_err(|_| "the state is not available")?;
    let tx = db.transaction()?;
    let value = work(&tx)?;
    tx.commit()?;
    Ok(value)
}

/// What a worker does after a step.
#[derive(Debug, PartialEq, Eq)]
pub enum Next {
    /// The next step at once.
    Step,
    /// A step when the bell rings or after this time.
    In(Duration),
    /// A step when the bell rings.
    Bell,
}

/// What a service does after its answers.
pub struct Worker {
    pub name: &'static str,
    pub bell: &'static Bell,
    pub step: fn(&Work<'_>) -> Result<Next>,
}

impl Worker {
    /// Takes one step after the other until the process ends. After a failure
    /// it waits for the bell or for a second.
    pub fn run(&self, work: &Work<'_>) {
        const LOOK: Duration = Duration::from_millis(50);
        let mut seen = 0;
        GOES.set(false);
        while !(work.closing)() {
            let next = (self.step)(work);
            GOES.set(!work.begins() || next.is_ok());
            let wait = match next {
                Ok(Next::Step) => continue,
                Ok(Next::Bell) => None,
                Ok(Next::In(wait)) => Some(wait),
                Err(error) => {
                    let text = match error {
                        Fault::Refused(refusal) => refusal.message,
                        Fault::Internal(text) => text,
                    };
                    work.host
                        .log(&format!("{} could not go on: {text}", self.name));
                    Some(Duration::from_secs(1))
                }
            };
            let until = wait.map(|wait| work.host.elapsed() + wait);
            while !(work.closing)() {
                let left = until.map(|at| at.saturating_sub(work.host.elapsed()));
                if left.is_some_and(|left| left.is_zero())
                    || self.bell.wait(&mut seen, left.unwrap_or(LOOK).min(LOOK))
                {
                    break;
                }
            }
        }
    }
}
