//! Python code of a service in the middle of a request. The code may call the
//! simulator itself, and it runs far longer than a service may hold the
//! database. So the service asks in one pass of the request, the host runs the
//! code without the database, and the service completes its answer in the next
//! pass of the same request. Nothing here stores or logs what the code gets or
//! gives, and no type shows it by Debug.
use crate::{dispatch::Fields, lookup::Lookup};
use std::{
    collections::BTreeMap,
    sync::{
        Arc, Mutex, MutexGuard, PoisonError,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};

/// What the host offers to services with Python code.
pub trait Interpreter {
    /// The ZIP with one more file and the paths that the ZIP then holds. None
    /// when the sandbox does not take it.
    fn bundle(
        &self,
        code: &[u8],
        file: (&str, &[u8]),
        handler: &str,
    ) -> Option<(Vec<u8>, Vec<String>)>;
}

/// A version of a stored object.
pub enum Stored {
    Missing,
    TooLarge,
    Data(Vec<u8>),
}

/// One run of a bundle. The code reaches the simulator as the role.
pub struct Run {
    pub region: String,
    pub role: String,
    pub code: Vec<u8>,
    pub handler: &'static str,
    pub event: Vec<u8>,
    pub context: BTreeMap<String, String>,
    pub environment: BTreeMap<String, String>,
    /// The time for the whole run, with the wait for a sandbox.
    pub limit: Duration,
    pub ticket: Ticket,
}

/// How a run ended.
pub enum End {
    /// The handler returned this JSON.
    Returned(Vec<u8>),
    /// The handler raised an error.
    Raised,
    /// The limit passed.
    Late,
    /// The sandbox or the caller ended the code.
    Stopped,
}

/// The name that a service gave a run, and whether the run is to stop.
type Entry = (String, Arc<AtomicBool>);

/// The runs of this process.
#[derive(Clone, Default)]
pub struct Running(Arc<Mutex<Vec<Entry>>>);

/// The place of a run among the running ones, until it is dropped.
pub struct Ticket(Running, Arc<AtomicBool>);

impl Running {
    fn entries(&self) -> MutexGuard<'_, Vec<Entry>> {
        self.0.lock().unwrap_or_else(PoisonError::into_inner)
    }

    pub fn enter(&self, name: &str) -> Ticket {
        let stop = Arc::new(AtomicBool::new(false));
        self.entries().push((name.into(), stop.clone()));
        Ticket(self.clone(), stop)
    }

    /// Stop every run of this name.
    pub fn stop(&self, name: &str) {
        for (_, stop) in self.entries().iter().filter(|(known, _)| known == name) {
            stop.store(true, Ordering::Release);
        }
    }
}

impl Ticket {
    pub fn stopped(&self) -> bool {
        self.1.load(Ordering::Acquire)
    }
}
impl Drop for Ticket {
    fn drop(&mut self) {
        self.0
            .entries()
            .retain(|(_, stop)| !Arc::ptr_eq(stop, &self.1));
    }
}

#[derive(Default)]
enum State {
    #[default]
    Idle,
    /// The interpreter starts once per process, outside the limit of a run.
    Starting,
    Asked(Box<Run>, Fields),
    Ended(End, Fields),
}

#[derive(Default)]
struct Passes {
    state: State,
    /// Whether the interpreter started. Unknown until a service asks.
    started: Option<bool>,
}

/// The host gives each request a new turn. Without one, no code runs.
#[derive(Clone, Default)]
pub struct Turn {
    passes: Arc<Mutex<Passes>>,
    pub running: Running,
}

impl Turn {
    pub fn new(running: Running) -> Self {
        Self {
            running,
            ..Self::default()
        }
    }
    fn passes(&self) -> MutexGuard<'_, Passes> {
        self.passes.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Whether the interpreter started. Nothing when that needs another pass.
    pub fn started(&self) -> Option<bool> {
        let mut passes = self.passes();
        if passes.started.is_none() {
            passes.state = State::Starting;
        }
        passes.started
    }

    /// Ask for a run, and keep what its end completes.
    pub fn ask(&self, run: Run, kept: Fields) {
        self.passes().state = State::Asked(Box::new(run), kept);
    }

    /// The end of the run that an earlier pass asked for, and what it kept.
    pub fn end(&self) -> Option<(End, Fields)> {
        let mut passes = self.passes();
        match std::mem::take(&mut passes.state) {
            State::Ended(end, kept) => Some((end, kept)),
            other => {
                passes.state = other;
                None
            }
        }
    }

    /// Whether the last pass asked. Without that its reply is final.
    pub fn asked(&self) -> bool {
        matches!(self.passes().state, State::Starting | State::Asked(..))
    }

    /// Do what the last pass asked for. The caller holds no database.
    pub fn work(&self, start: impl FnOnce() -> bool, run: impl FnOnce(&Run) -> End) {
        let state = std::mem::take(&mut self.passes().state);
        let (state, started) = match state {
            State::Starting => (State::Idle, Some(start())),
            State::Asked(asked, kept) => {
                let end = run(&asked);
                (State::Ended(end, kept), Some(true))
            }
            other => (other, self.passes().started),
        };
        *self.passes() = Passes { state, started };
    }
}

/// The turn of this request, if the process has an interpreter.
pub fn turn<'a>(q: &Lookup<'a, '_, '_, '_>) -> Option<&'a Turn> {
    q.call.request.extensions().get()
}

#[test]
fn a_stop_reaches_only_running_code_of_its_name() {
    let running = Running::default();
    let (ended, first, second) = (running.enter("a"), running.enter("a"), running.enter("b"));
    drop(ended);
    assert_eq!(running.entries().len(), 2);
    running.stop("a");
    assert!(first.stopped() && !second.stopped());
    // A later run of the same name is another one.
    assert!(!running.enter("a").stopped());
}

#[test]
fn a_request_starts_the_interpreter_before_it_runs_code() {
    let turn = Turn::default();
    assert!(!turn.asked());
    assert_eq!(turn.started(), None);
    assert!(turn.asked());
    turn.work(|| true, |_| unreachable!("nothing was asked"));
    assert_eq!((turn.started(), turn.asked()), (Some(true), false));
    let run = Run {
        region: String::new(),
        role: String::new(),
        code: Vec::new(),
        handler: "",
        event: Vec::new(),
        context: BTreeMap::new(),
        environment: BTreeMap::new(),
        limit: Duration::ZERO,
        ticket: turn.running.enter("a"),
    };
    turn.ask(run, Fields::new());
    assert!(turn.asked() && turn.end().is_none());
    turn.work(|| unreachable!("it is running"), |_| End::Late);
    assert!(!turn.asked());
    assert!(matches!(turn.end(), Some((End::Late, _))));
    assert!(turn.end().is_none() && turn.running.entries().is_empty());
}
