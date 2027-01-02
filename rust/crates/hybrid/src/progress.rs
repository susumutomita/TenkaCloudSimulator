//! Tells the operator how far the stacks and builds are. A program that deploys an
//! application often shows nothing for minutes, and a build that a stack or a state
//! machine starts has no terminal at all.
mod stacks;

use crate::{
    builds::routes::Course, clock::Ctx, emulator::Emulator, form::Form, ports::Progress,
    resources::OwnParts, start::Start,
};
use anyhow::Result;
use std::{
    collections::{BTreeMap, BTreeSet},
    io::Write,
    sync::{Arc, Mutex, MutexGuard, PoisonError},
    time::Duration,
};
use tenka_sim_rules::policy::is_printable;
use tokio::{
    sync::watch,
    task::JoinSet,
    time::{Instant, MissedTickBehavior, interval_at},
};

/// How many looks in a row may fail.
const PATIENCE: usize = 6;
/// The most characters of a line.
const LONGEST: usize = 600;

/// The time between two looks, the shortest and the longest one between two lines
/// about the same work, and how long one look may take.
#[derive(Clone, Copy)]
struct Times {
    tick: Duration,
    pause: Duration,
    silence: Duration,
    answer: Duration,
}

const TIMES: Times = Times {
    tick: Duration::from_secs(5),
    pause: Duration::from_secs(15),
    silence: Duration::from_secs(60),
    answer: Duration::from_secs(30),
};

/// What one look at some work shows. An empty text ends it without a line.
#[derive(Clone, Debug, Default, PartialEq)]
struct Look {
    name: String,
    text: String,
    done: bool,
}

trait Work: Send + 'static {
    /// This may wait for the emulator.
    fn look(&mut self, ctx: &Ctx) -> Result<Look>;
    /// Nobody answers any more.
    fn lost(&mut self) {}
}

pub struct Reports {
    emulator: Arc<Emulator>,
    /// What Tenka makes of the stacks, if it makes anything.
    parts: Option<Arc<dyn OwnParts>>,
    output: Mutex<Box<dyn Write + Send>>,
    times: Times,
    work: Mutex<JoinSet<()>>,
    /// The IDs of the stacks that somebody watches.
    stacks: Mutex<BTreeSet<String>>,
    builds: Mutex<BTreeMap<String, Arc<Mutex<Look>>>>,
    stop: watch::Receiver<bool>,
}

fn open<T: ?Sized>(lock: &Mutex<T>) -> MutexGuard<'_, T> {
    lock.lock().unwrap_or_else(PoisonError::into_inner)
}

/// Names and reasons come from templates and services, so nothing in them may
/// control the terminal.
fn plain_line(text: &str) -> String {
    let words: Vec<&str> = text
        .split(|c: char| c == ' ' || !is_printable(c))
        .filter(|word| !word.is_empty())
        .collect();
    let line = words.join(" ");
    match line.char_indices().nth(LONGEST) {
        Some((end, _)) => format!("{}…", &line[..end]),
        None => line,
    }
}

fn stopwatch(time: Duration) -> String {
    format!("{}:{:02}", time.as_secs() / 60, time.as_secs() % 60)
}

/// The last line about some work.
#[derive(Default)]
struct Told {
    text: String,
    at: Option<Instant>,
}

impl Told {
    /// Whether the operator should read this now.
    fn lacks(&self, look: &Look, times: &Times) -> bool {
        let rest = self.at.map_or(Duration::MAX, |at| at.elapsed());
        !look.text.is_empty()
            && (look.done || look.text != self.text && rest >= times.pause || rest >= times.silence)
    }
}

impl Reports {
    /// Nothing unless the operator left the owners of some work to this simulator.
    pub fn open(start: &Start, parts: Option<Arc<dyn OwnParts>>) -> Option<Arc<Self>> {
        start
            .completed
            .then(|| Self::to(start, parts, Box::new(std::io::stdout()), TIMES))
    }

    fn to(
        start: &Start,
        parts: Option<Arc<dyn OwnParts>>,
        output: Box<dyn Write + Send>,
        times: Times,
    ) -> Arc<Self> {
        Arc::new(Self {
            emulator: start.emulator.clone(),
            parts,
            output: Mutex::new(output),
            times,
            work: Mutex::default(),
            stacks: Mutex::default(),
            builds: Mutex::default(),
            stop: start.stop.clone(),
        })
    }

    /// Waits for the looks that go on. The end of the start stops them.
    pub async fn close(&self) {
        let mut work = std::mem::take(&mut *open(&self.work));
        while work.join_next().await.is_some() {}
    }

    /// Writes one line. An operator who reads no more loses only the line.
    fn tell(&self, line: &str) {
        let _ = writeln!(open(&self.output), "[progress] {}", plain_line(line));
    }

    /// Tells about a page and the command that opens it.
    pub fn page(&self, address: &str, command: &str) {
        self.tell(&format!(
            "{address} is published. A browser that reaches it: {command}"
        ));
    }

    /// Looks at some work until it is done, or until it is lost because nobody answers.
    fn watch(self: &Arc<Self>, work: impl Work) {
        if *self.stop.borrow() {
            return;
        }
        let task = self.clone().follow(work);
        let mut all = open(&self.work);
        while all.try_join_next().is_some() {}
        all.spawn_on(task, self.emulator.runtime());
    }

    async fn follow(self: Arc<Self>, mut work: impl Work) {
        let times = self.times;
        let (start, mut failures, mut told) = (Instant::now(), 0, Told::default());
        let mut ticker = interval_at(start + times.tick, times.tick);
        ticker.set_missed_tick_behavior(MissedTickBehavior::Delay);
        let mut stop = self.stop.clone();
        loop {
            tokio::select! {
                biased;
                _ = stop.wait_for(|stop| *stop) => return,
                _ = ticker.tick() => {}
            }
            let ctx = Ctx::lasting(times.answer).stopped_by(self.stop.clone());
            let looked = tokio::task::spawn_blocking(move || {
                let look = work.look(&ctx);
                (work, look)
            });
            let Ok((same, look)) = looked.await else {
                return; // The program ends.
            };
            work = same;
            let Ok(look) = look else {
                failures += 1;
                if failures == PATIENCE {
                    work.lost();
                    return;
                }
                continue;
            };
            failures = 0;
            if told.lacks(&look, &times) {
                let passed = stopwatch(start.elapsed());
                self.tell(&format!("{}, {passed}: {}", look.name, look.text));
                told = Told {
                    text: look.text.clone(),
                    at: Some(Instant::now()),
                };
            }
            if look.done || look.text.is_empty() {
                return;
            }
        }
    }
}

/// The reports as the parts use them.
pub struct Reporter(pub Arc<Reports>);

impl Progress for Reporter {
    fn called(&self, region: &str, form: &Form) {
        if stacks::CALLS.contains(&form.get("Action")) {
            self.0.watch(stacks::Watched::new(&self.0, region, form));
        }
    }
}

/// A build that runs in a container.
struct Build(Arc<Mutex<Look>>);

impl Work for Build {
    fn look(&mut self, _: &Ctx) -> Result<Look> {
        Ok(open(&self.0).clone())
    }
}

impl Course for Reporter {
    fn build(&self, name: &str, text: &str, done: bool) {
        let look = Look {
            name: name.into(),
            text: text.into(),
            done,
        };
        let mut builds = open(&self.0.builds);
        if let Some(known) = builds.get(name) {
            *open(known) = look;
            if done {
                builds.remove(name);
            }
        } else if !done {
            let state = Arc::new(Mutex::new(look));
            builds.insert(name.into(), state.clone());
            drop(builds);
            self.0.watch(Build(state));
        }
    }
}

#[test]
fn a_line_is_plain_and_bounded() {
    assert_eq!(plain_line("a\u{1b}[31m \n b\u{200b}"), "a [31m b");
    let long = plain_line(&"ä".repeat(700));
    assert_eq!((long.chars().count(), long.ends_with('…')), (601, true));
    assert_eq!(stopwatch(Duration::from_millis(125_900)), "2:05");
}

#[test]
fn a_line_comes_after_a_change_or_a_long_silence() {
    let look = |text: &str, done| Look {
        text: text.into(),
        done,
        ..Look::default()
    };
    let none = Told::default();
    assert!(none.lacks(&look("a", false), &TIMES) && !none.lacks(&look("", true), &TIMES));
    let times = |pause, silence| Times {
        pause: Duration::from_secs(pause),
        silence: Duration::from_secs(silence),
        ..TIMES
    };
    let told = Told {
        text: "a".into(),
        at: Some(Instant::now()),
    };
    assert!(told.lacks(&look("a", true), &TIMES) && !told.lacks(&look("b", false), &TIMES));
    assert!(told.lacks(&look("b", false), &times(0, 9)));
    assert!(!told.lacks(&look("a", false), &times(0, 9)));
    assert!(told.lacks(&look("a", false), &times(9, 0)));
}
