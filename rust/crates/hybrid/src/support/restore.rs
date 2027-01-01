//! The worker that gives the settings of earlier starts to the emulator, and the
//! requests that wait for it.
use super::{kept::Kept, setting::public_failure};
use crate::{
    clock::{Ctx, TICK},
    failure::EmulatorFailure,
    say,
};
use std::{
    sync::{Condvar, Mutex, MutexGuard, PoisonError},
    time::Duration,
};
use tokio::time::Instant;

/// The longest time between two late attempts.
const PAUSE: Duration = Duration::from_secs(60);

#[derive(Clone, Copy, Debug)]
pub struct Times {
    /// For the settings at the start.
    pub wait: Duration,
    pub retry: Duration,
}

impl Default for Times {
    fn default() -> Self {
        Self {
            wait: Duration::from_secs(20),
            retry: Duration::from_secs(1),
        }
    }
}

#[derive(Default)]
struct Signals {
    /// No request waits for a setting any more.
    restored: bool,
    /// Somebody asks for the next round now.
    hurry: bool,
    /// The rounds that did not reach the emulator.
    away: u64,
}

pub struct Waits {
    times: Times,
    signals: Mutex<Signals>,
    changed: Condvar,
}

impl Waits {
    pub fn new(times: Times) -> Self {
        Self {
            times,
            signals: Mutex::default(),
            changed: Condvar::new(),
        }
    }

    fn signals(&self) -> MutexGuard<'_, Signals> {
        self.signals.lock().unwrap_or_else(PoisonError::into_inner)
    }

    fn signal(&self, change: impl FnOnce(&mut Signals)) {
        change(&mut self.signals());
        self.changed.notify_all();
    }

    /// Waits until `done`, or for a limited time. It tells whether the work can go on.
    fn until(&self, ctx: &Ctx, limit: Duration, done: impl Fn(&mut Signals) -> bool) -> bool {
        let end = Instant::now() + limit;
        let mut signals = self.signals();
        loop {
            if ctx.ended() {
                return false;
            }
            let left = end.saturating_duration_since(Instant::now());
            if done(&mut signals) || left.is_zero() {
                return true;
            }
            signals = self
                .changed
                .wait_timeout(signals, left.min(TICK))
                .unwrap_or_else(PoisonError::into_inner)
                .0;
        }
    }

    /// Gives a request the settings of earlier starts. If the emulator cannot be
    /// reached, the request goes on at once and tells so itself.
    pub fn wait(&self, ctx: &Ctx) {
        let away = {
            let mut signals = self.signals();
            if signals.restored {
                return;
            }
            signals.hurry = true;
            signals.away
        };
        self.changed.notify_all();
        self.until(ctx, self.times.wait, |signals| {
            signals.restored || signals.away != away
        });
    }
}

/// Lets the requests go on, however the worker ends.
struct Release<'a>(&'a Waits);

impl Drop for Release<'_> {
    fn drop(&mut self) {
        self.0.signal(|signals| signals.restored = true);
    }
}

/// Gives the emulator every setting that it takes. Requests wait for that until an
/// emulator that answers has had its time. The attempts go on after that, because a
/// kept setting that is missing is a fault that nobody sees.
pub fn restore(kept: &Kept, ctx: &Ctx, mut pending: Vec<String>) {
    let waits = &kept.waits;
    let _release = Release(waits);
    // The first of the last answers without a gap.
    let mut since: Option<Instant> = None;
    let (mut late, mut pause) = (false, waits.times.retry);
    loop {
        let mut reached = true;
        let last = !late && since.is_some_and(|since| since.elapsed() >= waits.times.wait);
        pending.retain(|id| {
            if !reached {
                return true;
            }
            let Err(error) = kept.add(ctx, id) else {
                return false;
            };
            reached = EmulatorFailure::of(&error).is_some();
            if last && reached {
                say(format_args!(
                    "the AWS Emulator does not take {} of an earlier start yet: {}. The simulator keeps trying",
                    kept.describe(ctx, id),
                    public_failure(&error)
                ));
            }
            true
        });
        if pending.is_empty() {
            return;
        }
        if !reached {
            // An emulator that starts later still gets all its time.
            since = None;
            waits.signal(|signals| signals.away += 1);
        } else if since.is_none() {
            since = Some(Instant::now());
        } else if last {
            late = true;
            waits.signal(|signals| signals.restored = true);
        }
        if late {
            pause = (2 * pause).min(PAUSE);
        }
        let hurried = |signals: &mut Signals| !reached && std::mem::take(&mut signals.hurry);
        if !waits.until(ctx, pause, hurried) {
            return;
        }
    }
}
