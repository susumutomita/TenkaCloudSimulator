//! Runs a program. Its threads take turns and never run at the same time.
use super::{
    Driver, Entry, Input, Program,
    ground::{Ground, limit},
    json,
    source::{Block, Loop, Routine},
    value::{Fail, Fault, List, MAX_DATA, Place, R, Value, key_error, memory_error},
};
use crate::moment::SECOND;
use std::{
    cell::{Cell, RefCell},
    collections::{BTreeMap, VecDeque},
    future::{Future, poll_fn},
    pin::Pin,
    rc::Rc,
    sync::Arc,
    task::{Context, Poll, Waker},
};

mod evaluate;
mod steps;

const MAX_STEPS: usize = 100_000;
/// Branches and iterations that run at once.
const MAX_THREADS: usize = 20;
const MAX_UNHANDLED: usize = 100;
const MAX_DURATION: i128 = 365 * 86_400 * SECOND;
/// Steps in the history of an execution.
const MAX_ENTRIES: usize = 1000;
/// The cost of a step with its entry.
const STEP: usize = 500;

struct Machine<'p> {
    ground: Ground<'p>,
    program: &'p Program,
    steps: Cell<usize>,
    entries: RefCell<Vec<Entry>>,
    /// The routine and the name of the last step that began.
    current: Cell<(&'p str, &'p str)>,

    threads: RefCell<Vec<Rc<Thread<'p>>>>,
    ready: RefCell<VecDeque<Rc<Thread<'p>>>>,
    /// The ones that wait, with the end of their wait.
    asleep: RefCell<Vec<(i128, Rc<Thread<'p>>)>>,
    forks: RefCell<Vec<Rc<Fork<'p>>>>,
    /// Branches and iterations that do not wait for their own.
    active: Cell<usize>,
    unhandled: Cell<usize>,
}

/// A part of the work of a thread. One that needs another puts it on top of
/// the list of its thread and waits. So however deep the calls of a workflow
/// are, the stack of the simulator is not.
type Job<'p> = Pin<Box<dyn Future<Output = ()> + 'p>>;
/// What a part computes.
type Work<'p, T> = Pin<Box<dyn Future<Output = R<T>> + 'p>>;

/// Runs main, a branch or an iteration.
struct Thread<'p> {
    m: Rc<Machine<'p>>,
    env: RefCell<Rc<Env<'p>>>,
    routine: Cell<&'p Routine>,
    calls: Cell<usize>,
    /// Of parallel steps around it.
    levels: Cell<usize>,
    parent: Cell<i64>,
    last: Cell<i64>,
    jobs: RefCell<Vec<Job<'p>>>,
    /// The parallel step that it is a part of, and which part.
    fork: Option<(Rc<Fork<'p>>, usize)>,
    result: RefCell<R<Value>>,
}

/// The variables of a scope that runs.
#[derive(Default)]
struct Env<'p> {
    outer: Option<Rc<Env<'p>>>,
    vars: RefCell<BTreeMap<&'p str, Value>>,
    size: Cell<usize>,
}

/// A parallel step that runs.
struct Fork<'p> {
    parent: Rc<Thread<'p>>,
    entry: &'p str,
    ways: Ways<'p>,
    count: usize,
    next: Cell<usize>,
    running: Cell<usize>,
    limit: usize,
    failures: RefCell<Vec<Value>>,
    truncated: Cell<bool>,
}
enum Ways<'p> {
    Loop(&'p Loop, Over),
    Branches(&'p [(String, Block)]),
}
/// The values of a loop.
enum Over {
    List(Arc<List>),
    Integers(i64),
    Doubles(f64),
}
impl Over {
    fn at(&self, i: usize) -> Value {
        match self {
            Self::List(list) => list.items.get(i).cloned().unwrap_or(Value::Null),
            Self::Integers(first) => Value::Int(first.wrapping_add(i as i64)),
            Self::Doubles(first) => Value::Double(first + i as f64),
        }
    }
}

/// How a step or a block ends.
enum Signal<'p> {
    /// It goes on with the step after it.
    Next,
    /// The name of a step, break, continue or end.
    Jump(&'p str),
    /// The routine returns a value.
    Return(Value),
}

/// Runs main to its end and returns the history, the last step that began and
/// the result.
pub fn run<'p>(
    input: Input<'p>,
    driver: &'p mut dyn Driver,
) -> (Vec<Entry>, (&'p str, &'p str), R<Value>) {
    let argument = match input.argument {
        "" => Ok(Value::Null),
        text => json::decode(text.as_bytes()),
    };
    let argument = match argument {
        Ok(argument) => argument,
        Err(why) => return (Vec::new(), ("", ""), Err(why)),
    };
    let program = input.program;
    let main = &program.routines[program.main];
    let m = Rc::new(Machine {
        ground: Ground::new(input.environment, input.seed, input.began, driver),
        program,
        steps: Cell::new(0),
        entries: RefCell::default(),
        current: Cell::default(),
        threads: RefCell::default(),
        ready: RefCell::default(),
        asleep: RefCell::default(),
        forks: RefCell::default(),
        active: Cell::new(0),
        unhandled: Cell::new(0),
    });
    let thread = Rc::new(Thread {
        m: m.clone(),
        env: RefCell::default(),
        routine: Cell::new(main),
        calls: Cell::new(0),
        levels: Cell::new(0),
        parent: Cell::new(0),
        last: Cell::new(0),
        jobs: RefCell::default(),
        fork: None,
        result: RefCell::new(Ok(Value::Null)),
    });
    let t = thread.clone();
    m.start(thread.clone(), async move {
        let args = vec![argument; main.params.len().min(1)];
        let result = t.invoke(main, args).await;
        *t.result.borrow_mut() = result;
    });
    let result = m.turns(input.began + MAX_DURATION);
    // The jobs hold their threads, which hold them.
    for t in m.threads.take() {
        t.jobs.take();
    }
    m.ready.take();
    m.asleep.take();
    m.forks.take();
    let result = result.and_then(|()| thread.result.replace(Ok(Value::Null)));
    (m.entries.take(), m.current.get(), result)
}

impl<'p> Machine<'p> {
    /// Lets the threads run in turn until none is left.
    fn turns(&self, end: i128) -> R<()> {
        while !self.threads.borrow().is_empty() {
            self.launch();
            let next = self.ready.borrow_mut().pop_front();
            if let Some(t) = next {
                if t.resume() {
                    self.threads
                        .borrow_mut()
                        .retain(|other| !Rc::ptr_eq(other, &t));
                    if let Some((fork, i)) = &t.fork {
                        fork.running.set(fork.running.get() - 1);
                        self.active.set(self.active.get() - 1);
                        if let Err(Fail::Raised(fault)) = &*t.result.borrow() {
                            fork.add(self, *i, fault);
                        }
                    }
                }
                if let Some(why) = self.ground.ended() {
                    return Err(why);
                }
                continue;
            }
            let first = self.asleep.borrow().iter().map(|(until, _)| *until).min();
            let Some(first) = first else {
                return Err(Fail::Broken("no thread of the workflow can go on".into()));
            };
            let now = self.ground.wait(
                first.min(end),
                &mut self.entries.borrow_mut(),
                self.current.get(),
            )?;
            self.ground.now.set(now);
            if now >= end {
                let text = "The execution ran longer than one year";
                return Err(limit("TimeoutError", text.into()));
            }
            let mut asleep = self.asleep.borrow_mut();
            let mut awake: Vec<_> = asleep.extract_if(.., |(until, _)| *until <= now).collect();
            awake.sort_by_key(|(until, _)| *until);
            self.ready
                .borrow_mut()
                .extend(awake.into_iter().map(|(_, t)| t));
        }
        Ok(())
    }

    fn start(&self, t: Rc<Thread<'p>>, work: impl Future<Output = ()> + 'p) {
        t.jobs.borrow_mut().push(Box::pin(work));
        self.threads.borrow_mut().push(t.clone());
        self.ready.borrow_mut().push_back(t);
    }

    /// Starts the branches and iterations for which there is room, and lets the
    /// parallel steps go on that have none left.
    fn launch(&self) {
        self.forks.borrow_mut().retain(|f| {
            while f.next.get() < f.count
                && f.running.get() < f.limit
                && self.active.get() < MAX_THREADS
            {
                let i = f.next.replace(f.next.get() + 1);
                f.running.set(f.running.get() + 1);
                self.active.set(self.active.get() + 1);
                let t = f.parent.child(f, i);
                self.start(t.clone(), async move {
                    let result = t.branch().await.map(|()| Value::Null);
                    *t.result.borrow_mut() = result;
                });
            }
            let goes_on = f.next.get() < f.count || f.running.get() > 0;
            if !goes_on {
                self.ready.borrow_mut().push_back(f.parent.clone());
            }
            goes_on
        });
    }
}

impl<'p> Thread<'p> {
    /// A thread that starts where this one is.
    fn child(&self, fork: &Rc<Fork<'p>>, i: usize) -> Rc<Self> {
        Rc::new(Self {
            m: self.m.clone(),
            env: self.env.clone(),
            routine: self.routine.clone(),
            calls: self.calls.clone(),
            levels: self.levels.clone(),
            parent: self.parent.clone(),
            last: self.last.clone(),
            jobs: RefCell::default(),
            fork: Some((fork.clone(), i)),
            result: RefCell::new(Ok(Value::Null)),
        })
    }

    /// Runs until the thread waits, or to its end. True is for the end.
    fn resume(&self) -> bool {
        let mut context = Context::from_waker(Waker::noop());
        loop {
            let Some(mut job) = self.jobs.borrow_mut().pop() else {
                return true;
            };
            let below = self.jobs.borrow().len();
            if job.as_mut().poll(&mut context).is_ready() {
                continue;
            }
            let mut jobs = self.jobs.borrow_mut();
            let calls = jobs.len() > below;
            jobs.insert(below, job);
            if !calls {
                return false;
            }
        }
    }
    /// Does a part of the work and returns what it computes.
    fn call<T: 'p>(&self, work: Work<'p, T>) -> impl Future<Output = R<T>> + use<'p, T> {
        let result = Rc::new(Cell::new(None));
        let to = result.clone();
        self.jobs
            .borrow_mut()
            .push(Box::pin(async move { to.set(Some(work.await)) }));
        poll_fn(move |_| result.take().map_or(Poll::Pending, Poll::Ready))
    }
    /// Lets the other threads run until something makes this one ready.
    async fn park(&self) {
        let mut parked = false;
        poll_fn(|_| match std::mem::replace(&mut parked, true) {
            true => Poll::Ready(()),
            false => Poll::Pending,
        })
        .await;
    }
    async fn sleep(self: &Rc<Self>, until: i128) {
        if until > self.m.ground.now.get() {
            self.m.asleep.borrow_mut().push((until, self.clone()));
            self.park().await;
        }
    }

    /// Opens a scope. The caller gives the one before it to leave.
    fn enter(&self, outer: Option<Rc<Env<'p>>>) -> Rc<Env<'p>> {
        self.env.replace(Rc::new(Env {
            outer,
            ..Env::default()
        }))
    }
    /// Opens a scope inside the one of the thread.
    fn enter_inner(&self) -> Rc<Env<'p>> {
        let outer = self.env.borrow().clone();
        self.enter(Some(outer))
    }
    fn leave(&self, before: Rc<Env<'p>>) {
        let inner = self.env.replace(before);
        let used = &self.m.ground.used;
        used.set(used.get() - inner.size.get());
    }

    /// The scope of a variable, and its name.
    fn holder(&self, v: usize) -> (Rc<Env<'p>>, &'p str) {
        let v = &self.m.program.variables[v];
        let mut env = self.env.borrow().clone();
        for _ in 0..v.hops {
            if let Some(outer) = env.outer.clone() {
                env = outer;
            }
        }
        (env, &v.name)
    }
    fn read(&self, v: usize) -> R<Value> {
        let (env, name) = self.holder(v);
        match env.vars.borrow().get(name) {
            Some(v) => Ok(v.clone()),
            None => key_error(format!("the variable {name} has no value yet")),
        }
    }
    fn write(&self, v: usize, to: Value) -> R<()> {
        let (env, name) = self.holder(v);
        self.store(&env, name, to)
    }
    fn store(&self, env: &Env<'p>, name: &'p str, to: Value) -> R<()> {
        let mut vars = env.vars.borrow_mut();
        let before = vars.get(name).map_or(0, Value::size);
        let used = &self.m.ground.used;
        let after = used.get() - before + to.size();
        if to.size() > before && after > MAX_DATA {
            return memory_error(format!(
                "The variables are larger than the memory limit of {MAX_DATA} bytes"
            ));
        }
        used.set(after);
        env.size.set(env.size.get() - before + to.size());
        vars.insert(name, to);
        Ok(())
    }
}

impl<'p> Fork<'p> {
    /// Keeps the error of a branch or an iteration, without its payload when
    /// that would take most of the memory that is left.
    fn add(&self, m: &Machine<'p>, i: usize, fault: &Fault) {
        if fault.last {
            return;
        }
        m.unhandled.set(m.unhandled.get() + 1);
        if m.unhandled.get() > MAX_UNHANDLED {
            let _ = m.ground.fail::<()>(format!(
                "The execution has more than {MAX_UNHANDLED} unhandled exceptions in its parallel steps"
            ));
            return;
        }
        let mut failures = self.failures.borrow_mut();
        let taken: usize = failures.iter().map(Value::size).sum();
        let left = MAX_DATA.saturating_sub(m.ground.used.get()) * 9 / 10;
        let detail = Value::map(BTreeMap::from([
            ("context".into(), Value::text(&fault.context())),
            ("payload".into(), fault.payload.clone()),
        ]));
        let detail = detail.ok().filter(|detail| taken + detail.size() <= left);
        self.truncated.set(self.truncated.get() || detail.is_none());
        let failure = Value::map(BTreeMap::from([
            ("id".into(), Value::text(&i.to_string())),
            ("error".into(), detail.unwrap_or(Value::Null)),
        ]));
        failures.extend(failure);
    }

    /// The error of the whole step, if a part had one.
    fn end(&self) -> R<()> {
        let failures = self.failures.take();
        if failures.is_empty() {
            return Ok(());
        }
        let text = "UnhandledBranchError: One or more branches or iterations encountered an unhandled runtime error";
        let tags = ["UnhandledBranchError", "RuntimeError"].map(Value::text);
        let payload = Value::map(BTreeMap::from([
            ("branches".into(), Value::list(failures)?),
            ("message".into(), Value::text(text)),
            ("tags".into(), Value::list(tags.into())?),
            ("truncated".into(), Value::Bool(self.truncated.get())),
        ]))?;
        let fault = Fault::new(payload, text.into(), Place::default(), false);
        Err(Fail::Raised(fault.into()))
    }
}
