//! What the services share that go on working after their answer: the sign that
//! there is work, the stop of one run and the interpreter for scripts.
use crate::front::{Fault, Result};
use rusqlite::{Connection, Transaction};
use std::{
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

/// A Python program for the contained interpreter.
pub struct Script<'a> {
    pub source: &'a str,
    pub environment: BTreeMap<String, String>,
    /// The longest time between the start of the program and its end.
    pub limit: Duration,
    pub stop: Arc<AtomicBool>,
    /// Called once, when the interpreter has room and right before it starts.
    /// It does not start after a refusal.
    pub begin: Box<dyn FnOnce() -> bool + Send + 'a>,
}

/// How a program ended.
#[derive(Debug, PartialEq, Eq)]
pub enum End {
    Exit(i32),
    TimedOut,
    /// A limit of the sandbox, a stop from outside, or a refused start.
    Stopped,
}

/// What a worker may use. It holds no lock on the state between its steps.
pub struct Work<'a> {
    pub db: &'a Mutex<Connection>,
    pub host: &'a (dyn Host + Sync),
    /// The process is ending.
    pub closing: &'a (dyn Fn() -> bool + Sync),
    /// Runs a program to its end. None when the interpreter cannot start.
    pub python: &'a dyn Fn(Script<'_>) -> Option<End>,
}

impl Work<'_> {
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

/// One step of a worker. It reports whether there was work.
pub type Step = fn(&Work<'_>) -> Result<bool>;

/// A service that goes on working after its answers.
pub struct Worker {
    pub name: &'static str,
    pub bell: &'static Bell,
    pub step: Step,
}

impl Worker {
    /// Takes one step after the other until the process ends. Without work it
    /// waits for the bell, and after a failure also for a second.
    pub fn run(&self, work: &Work<'_>) {
        const LOOK: Duration = Duration::from_millis(50);
        let mut seen = 0;
        while !(work.closing)() {
            let again = match (self.step)(work) {
                Ok(true) => continue,
                Ok(false) => None,
                Err(error) => {
                    let text = match error {
                        Fault::Refused(refusal) => refusal.message,
                        Fault::Internal(text) => text,
                    };
                    work.host
                        .log(&format!("{} could not go on: {text}", self.name));
                    Some(work.host.elapsed() + Duration::from_secs(1))
                }
            };
            while !(work.closing)()
                && !self.bell.wait(&mut seen, LOOK)
                && again.is_none_or(|at| work.host.elapsed() < at)
            {}
        }
    }
}
