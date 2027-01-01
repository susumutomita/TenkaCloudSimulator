//! Runs the executions: up to ten at once, two of which compute while the
//! others sleep. One that has not ended when the process does goes on at the
//! next start.
use super::{
    BELL, RUNS,
    language::{self, Driver, Ended, Entry, Input, Raised, Stop, limit_error},
    store::{self, MOST_ACTIVE, Outcome},
};
use crate::{
    NUMBER, PROJECT,
    front::{Fault, Result},
    jobs::{LOOK, Next, Run, Work},
    moment,
};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Map, Value, json};
use std::{
    collections::{BTreeMap, BTreeSet},
    panic::{AssertUnwindSafe, catch_unwind},
    sync::{Condvar, Mutex, MutexGuard},
    thread,
    time::Duration,
};

/// A run that a stop interrupts begins again. One that never gets to store
/// anything new may be what stops the simulator.
const MOST_ATTEMPTS: i64 = 10;
/// A wait takes at least this long, so that a loop of very short ones does not
/// keep the database busy.
const SHORT_WAIT: Duration = Duration::from_millis(100);
/// After so many waits, one takes at least LONG_WAIT.
const MANY_WAITS: i64 = 100;
const LONG_WAIT: Duration = Duration::from_secs(1);
/// So many runs compute at once. The others wait or sleep.
const MOST_COMPUTING: usize = 2;
/// That a run computes in all, and how its refusal writes it.
const MOST_TIME: (Duration, &str) = (Duration::from_secs(60), "1m0s");
/// The steps of a source can stand in one another.
const STACK: usize = 32 << 20;

pub fn step(work: &Work<'_>) -> Result<Next> {
    Pool::new(MOST_TIME).run(work);
    Ok(Next::Bell)
}

/// The runs of one worker.
pub struct Pool {
    running: Mutex<BTreeSet<i64>>, // by the seq of the execution
    computing: Mutex<usize>,
    free: Condvar,
    most: (Duration, &'static str),
}

/// The right to compute, until it is dropped.
struct Place<'a>(&'a Pool);

impl Drop for Place<'_> {
    fn drop(&mut self) {
        *held(&self.0.computing) -= 1;
        self.0.free.notify_one();
    }
}

fn held<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(|e| e.into_inner())
}

/// An execution to run.
pub struct Job {
    seq: i64,
    id: String,
    location: String,
    workflow: String,
    argument: String,
    revision: String,
    started: String,
    seed: Vec<u8>,
    saved: i64,
    attempts: i64,
    source: String,
    environment: String,
    /// When its waits ended, in microseconds since 1970.
    waits: Vec<i64>,
    stop: Run<'static>,
}

impl Pool {
    pub fn new(most: (Duration, &'static str)) -> Self {
        Self {
            running: Mutex::default(),
            computing: Mutex::default(),
            free: Condvar::new(),
            most,
        }
    }

    /// Runs the executions until the process ends.
    #[expect(
        clippy::disallowed_methods,
        reason = "only a native process has this worker, and its runs end with it"
    )]
    pub fn run(&self, work: &Work<'_>) {
        let mut seen = 0;
        thread::scope(|scope| {
            while !(work.closing)() {
                let wait = match self.take(work) {
                    Ok(None) => None,
                    Ok(Some(job)) => {
                        let seq = job.seq;
                        held(&self.running).insert(seq);
                        let begun = thread::Builder::new().stack_size(STACK).spawn_scoped(
                            scope,
                            move || {
                                self.execute(work, job);
                                held(&self.running).remove(&seq);
                                BELL.ring();
                            },
                        );
                        match begun {
                            Ok(_) => continue,
                            Err(error) => {
                                held(&self.running).remove(&seq);
                                work.host
                                    .log(&format!("a workflow execution did not begin: {error}"));
                                Some(Duration::from_secs(1))
                            }
                        }
                    }
                    Err(error) => {
                        let error = told(error);
                        work.host.log(&format!(
                            "the workflow executions are not available: {error}"
                        ));
                        Some(Duration::from_secs(1))
                    }
                };
                BELL.rest(work, &mut seen, wait);
            }
        });
    }

    /// The next execution to run: an active one that no run has, which a stop
    /// interrupted, or else the oldest one that waits for its turn.
    pub fn take(&self, work: &Work<'_>) -> Result<Option<Job>> {
        work.transact(|tx| {
            let Some(seq) = self.pick(tx, &store::now(work.host))? else {
                return Ok(None);
            };
            let mut job = tx.query_row(
                "UPDATE gcp_workflows_executions SET attempts=attempts+1 WHERE seq=?
                 RETURNING id, location, workflow, argument, revision_id, started, seed, saved, attempts,
                 (SELECT source FROM gcp_workflows_revisions r WHERE r.seq=revision),
                 (SELECT environment FROM gcp_workflows_revisions r WHERE r.seq=revision)",
                [seq],
                |r| {
                    let id: String = r.get(0)?;
                    Ok(Job {
                        seq,
                        location: r.get(1)?,
                        workflow: r.get(2)?,
                        argument: r.get(3)?,
                        revision: r.get(4)?,
                        started: r.get(5)?,
                        seed: r.get(6)?,
                        saved: r.get(7)?,
                        attempts: r.get(8)?,
                        source: r.get(9)?,
                        environment: r.get(10)?,
                        waits: Vec::new(),
                        // Before the state is free: no cancel comes too early.
                        stop: RUNS.begin(&id),
                        id,
                    })
                },
            )?;
            if job.attempts <= MOST_ATTEMPTS {
                job.waits = tx
                    .prepare("SELECT ended FROM gcp_workflows_waits WHERE execution=? ORDER BY number")?
                    .query_map([seq], |r| r.get(0))?
                    .collect::<rusqlite::Result<_>>()?;
            }
            Ok(Some(job))
        })
    }

    fn pick(&self, tx: &Transaction<'_>, now: &str) -> Result<Option<i64>> {
        let active = tx
            .prepare(
                "SELECT seq FROM gcp_workflows_executions WHERE project=? AND ended='' AND state='ACTIVE' ORDER BY seq",
            )?
            .query_map([PROJECT.get()], |r| r.get(0))?
            .collect::<rusqlite::Result<Vec<i64>>>()?;
        let running = held(&self.running);
        if let Some(seq) = active.iter().find(|seq| !running.contains(seq)) {
            return Ok(Some(*seq));
        }
        if active.len() as i64 >= MOST_ACTIVE {
            return Ok(None);
        }
        Ok(tx
            .query_row(
                "UPDATE gcp_workflows_executions SET state='ACTIVE', started=? WHERE seq=(
                 SELECT seq FROM gcp_workflows_executions WHERE project=? AND ended='' AND state='QUEUED' ORDER BY seq LIMIT 1) RETURNING seq",
                [now, PROJECT.get()],
                |r| r.get(0),
            )
            .optional()?)
    }

    /// Waits for the right to compute, None when the run ends before.
    fn enter(&self, ended: impl Fn() -> bool) -> Option<Place<'_>> {
        let mut computing = held(&self.computing);
        while !ended() {
            if *computing < MOST_COMPUTING {
                *computing += 1;
                return Some(Place(self));
            }
            computing = self
                .free
                .wait_timeout(computing, LOOK)
                .unwrap_or_else(|e| e.into_inner())
                .0;
        }
        None
    }

    /// Runs an execution to its end, or until the process or a caller stops it.
    fn execute(&self, work: &Work<'_>, job: Job) {
        let name = job.id.clone();
        let mut run = Running {
            work,
            pool: self,
            place: None,
            began: Duration::ZERO,
            computed: Duration::ZERO,
            waits: 0,
            job,
        };
        let stored = run.go().and_then(|end| {
            let Some((ended, how)) = end else {
                return Ok(());
            };
            work.transact(|tx| {
                if let Some(Ended {
                    entries,
                    current: (routine, step),
                    ..
                }) = &ended
                    && !store::keep(tx, run.job.seq, entries, (routine, step))?
                {
                    return Ok(());
                }
                store::finish(tx, work.host, run.job.seq, &how).map(|_| ())
            })
        });
        if let Err(error) = stored {
            // The state could not be stored. The run begins again.
            let error = told(error);
            work.host.log(&format!(
                "the workflow execution {name} was interrupted: {error}"
            ));
            let until = work.host.elapsed() + Duration::from_secs(1);
            while !run.halted() && work.host.elapsed() < until {
                let _ = work.host.blocking_sleep(LOOK);
            }
        }
    }
}

fn told(error: Fault) -> String {
    match error {
        Fault::Refused(refusal) => refusal.message,
        Fault::Internal(text) => text,
    }
}

/// An execution that runs, as the language sees what is outside of it.
struct Running<'a, 'w> {
    work: &'a Work<'w>,
    pool: &'a Pool,
    place: Option<Place<'a>>,
    /// Since when it computes, and how long it did before its last wait.
    began: Duration,
    computed: Duration,
    waits: i64,
    job: Job,
}

type End = Option<(Option<Ended>, Outcome)>;

impl Running<'_, '_> {
    fn halted(&self) -> bool {
        self.job.stop.stopped() || (self.work.closing)()
    }

    /// None when the run stops before the end of the execution.
    fn go(&mut self) -> Result<End> {
        let pool = self.pool;
        self.place = pool.enter(|| self.halted());
        if self.place.is_none() {
            return Ok(None);
        }
        let end = catch_unwind(AssertUnwindSafe(|| self.calculate())).unwrap_or_else(|_| {
            self.work.host.log(&format!(
                "the workflow execution {} stopped with a panic",
                self.job.id
            ));
            Ok(internal("The simulator could not run this step"))
        });
        self.place = None;
        if self.halted() { Ok(None) } else { end }
    }

    fn calculate(&mut self) -> Result<End> {
        if self.job.attempts > MOST_ATTEMPTS {
            return Ok(internal(&format!(
                "The simulator stopped, or could not store the state of the execution, in each of {MOST_ATTEMPTS} runs"
            )));
        }
        let program = match language::build(&self.job.source) {
            Ok(program) => program,
            Err(error) => {
                return Ok(internal(&format!(
                    "The stored workflow cannot be built: {error}"
                )));
            }
        };
        let Some(began) = moment::parse(&self.job.started) else {
            return Ok(internal("The stored execution is damaged"));
        };
        let argument = self.job.argument.clone();
        if !argument.is_empty() && language::check_json(&argument).is_err() {
            return Ok(internal("The stored argument is damaged"));
        }
        let input = Input {
            program: &program,
            environment: self.environment(),
            seed: self.job.seed.clone(),
            began,
            argument: &argument,
        };
        self.began = self.work.host.elapsed();
        let mut ended = language::run(input, self);
        let how = match std::mem::replace(&mut ended.result, Err(Stop::Halted)) {
            Ok(result) => Outcome {
                state: "SUCCEEDED",
                result,
                error: Value::Null,
            },
            Err(Stop::Raised(raised)) => failed(&raised),
            Err(Stop::Halted) => return Ok(None),
            Err(Stop::Broken(error)) => return Err(error.into()),
        };
        Ok(Some((Some(ended), how)))
    }

    fn environment(&self) -> BTreeMap<String, String> {
        // The simulator wrote it, and null for none.
        let given: Option<BTreeMap<String, String>> =
            serde_json::from_str(&self.job.environment).unwrap_or_default();
        let mut all = given.unwrap_or_default();
        for (name, value) in [
            ("LOCATION", self.job.location.as_str()),
            ("PROJECT_ID", PROJECT.get()),
            ("PROJECT_NUMBER", NUMBER.get()),
            ("WORKFLOW_EXECUTION_ID", &self.job.id),
            ("WORKFLOW_ID", &self.job.workflow),
            ("WORKFLOW_REVISION_ID", &self.job.revision),
        ] {
            all.insert(format!("GOOGLE_CLOUD_{name}"), value.into());
        }
        all
    }

    /// Stores what the wait with this number needs after a stop. false is that
    /// the execution has an end.
    fn save(&self, entries: &[Entry], current: (&str, &str)) -> Result<bool> {
        self.work.transact(|tx| {
            if self.waits > self.job.saved && !store::keep(tx, self.job.seq, entries, current)? {
                return Ok(false);
            }
            let changed = tx.execute(
                "UPDATE gcp_workflows_executions SET saved=?, attempts=0 WHERE seq=? AND ended=''",
                params![self.waits, self.job.seq],
            )?;
            Ok(changed == 1)
        })
    }

    /// Sleeps until the time has come and lets another run compute meanwhile.
    fn doze(&mut self, until: i128) -> std::result::Result<i128, Stop> {
        let host = self.work.host;
        let least = if self.waits > MANY_WAITS {
            LONG_WAIT
        } else {
            SHORT_WAIT
        };
        self.place = None;
        let least = host.elapsed() + least;
        loop {
            let left = u64::try_from((until - host.unix_nanos()).max(0)).unwrap_or(u64::MAX);
            let left = Duration::from_nanos(left).max(least.saturating_sub(host.elapsed()));
            if self.halted() {
                return Err(Stop::Halted);
            }
            if left.is_zero() {
                break;
            }
            host.blocking_sleep(left.min(LOOK)).map_err(Stop::Broken)?;
        }
        // The machine compares times of a microsecond, which is what is stored.
        let now = host.unix_nanos().max(until).div_euclid(1000) * 1000 + 1000;
        let pool = self.pool;
        self.place = pool.enter(|| self.halted());
        if self.place.is_none() {
            return Err(Stop::Halted);
        }
        Ok(now)
    }

    fn rest(
        &mut self,
        until: i128,
        entries: &mut [Entry],
        current: (&str, &str),
    ) -> std::result::Result<i128, Stop> {
        let broken = |error| Stop::Broken(told(error));
        self.waits += 1;
        let past = self.job.waits.len() as i64;
        // The history of a wait that ended is stored, and so is the one of the
        // wait that the last stop interrupted.
        if self.waits > self.job.saved || self.waits == past + 1 {
            if !self.save(entries, current).map_err(broken)? {
                return Err(Stop::Halted);
            }
            self.job.saved = self.waits;
        }
        for entry in entries {
            entry.changed = false;
        }
        let known = usize::try_from(self.waits - 1).ok();
        if let Some(ended) = known.and_then(|i| self.job.waits.get(i)) {
            return Ok(i128::from(*ended) * 1000);
        }
        let now = self.doze(until)?;
        let changed = self.work.transact(|tx| {
            Ok(tx.execute(
                "INSERT INTO gcp_workflows_waits(execution,number,ended) SELECT seq,?,? FROM gcp_workflows_executions WHERE seq=? AND ended=''",
                params![self.waits, (now / 1000) as i64, self.job.seq],
            )?)
        });
        match changed.map_err(broken)? {
            1 => Ok(now),
            _ => Err(Stop::Halted),
        }
    }
}

impl Driver for Running<'_, '_> {
    fn now(&self) -> i128 {
        self.work.host.unix_nanos()
    }

    fn interrupted(&mut self) -> Option<Stop> {
        let (most, text) = self.pool.most;
        if self.computed + self.work.host.elapsed().saturating_sub(self.began) > most {
            return Some(Stop::Raised(Box::new(limit_error(
                "ResourceLimitError",
                format!("The execution computed for more than {text}, the limit of the simulator"),
            ))));
        }
        self.halted().then_some(Stop::Halted)
    }

    fn wait(
        &mut self,
        until: i128,
        entries: &mut [Entry],
        current: (&str, &str),
    ) -> std::result::Result<i128, Stop> {
        let host = self.work.host;
        self.computed += host.elapsed().saturating_sub(self.began);
        let now = self.rest(until, entries, current);
        self.began = host.elapsed();
        now
    }
}

/// The end of an execution that the simulator cannot run.
fn internal(text: &str) -> End {
    Some((None, failed(&limit_error("SystemError", text.into()))))
}

/// An error as the execution has it.
fn failed(raised: &Raised) -> Outcome {
    let mut error = Map::new();
    error.insert("payload".into(), raised.payload_json().into());
    let context = raised.context();
    if !context.is_empty() {
        error.insert("context".into(), context.into());
    }
    if !raised.trace.is_empty() {
        let elements = raised.trace.iter().map(|at| {
            let mut position = json!({"line": at.line.to_string()});
            if at.column > 0 {
                position["column"] = at.column.to_string().into();
                position["length"] = at.length.to_string().into();
            }
            json!({"step": at.step, "routine": at.routine, "position": position})
        });
        error.insert(
            "stackTrace".into(),
            json!({"elements": elements.collect::<Vec<_>>()}),
        );
    }
    Outcome {
        state: "FAILED",
        result: String::new(),
        error: error.into(),
    }
}
