//! Native blocking catalog workers. Give each loop its own Worker.
//! The caller starts and joins the thread, and supplies monotonic elapsed
//! time and logging from its host. Steps may check cancellation themselves.
use std::{
    fmt::Display,
    sync::{Condvar, Mutex, MutexGuard},
    time::Duration,
};

const SECOND: Duration = Duration::from_secs(1);

#[derive(Default)]
struct State {
    stopped: bool,
    pending: bool,
}

#[derive(Default)]
pub struct Worker {
    #[cfg(feature = "python")]
    pub(super) slot: super::program::Slot,
    state: Mutex<State>,
    changed: Condvar,
}

impl Worker {
    fn lock(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(|e| e.into_inner())
    }

    pub fn stopped(&self) -> bool {
        self.lock().stopped
    }

    pub fn stop(&self) {
        self.lock().stopped = true;
        #[cfg(feature = "python")]
        self.stop_guest(|_| true);
        self.changed.notify_all();
    }

    /// A buffered notification survives a busy step. Additional notifications
    /// coalesce until the consumer takes this one.
    pub fn wake(&self) {
        let mut state = self.lock();
        if !state.stopped && !state.pending {
            state.pending = true;
            self.changed.notify_one();
        }
    }

    /// Return the observed time on a tick. When a wake wins, no timestamp
    /// is needed by the caller. Never invoke injected code while locked.
    fn wait(
        &self,
        deadline: Option<Duration>,
        wakes: bool,
        elapsed: &impl Fn() -> Duration,
    ) -> Option<Duration> {
        loop {
            let now = if deadline.is_some() {
                elapsed()
            } else {
                Duration::ZERO
            };
            let mut state = self.lock();
            if state.stopped {
                return None;
            }
            if wakes && std::mem::take(&mut state.pending) {
                return Some(now);
            }
            if let Some(at) = deadline {
                if now >= at {
                    return Some(now);
                }
                drop(
                    self.changed
                        .wait_timeout(state, at - now)
                        .unwrap_or_else(|e| e.into_inner()),
                );
            } else {
                drop(self.changed.wait(state).unwrap_or_else(|e| e.into_inner()));
            }
        }
    }

    /// Wait for the first tick before draining. Missed ticks coalesce and
    /// the next tick remains aligned to the start of this loop.
    pub fn work_every_second<E: Display>(
        &self,
        failed: &str,
        elapsed: impl Fn() -> Duration,
        mut log: impl FnMut(&str),
        mut step: impl FnMut(&Worker) -> Result<bool, E>,
    ) {
        let mut next = elapsed().saturating_add(SECOND);
        while let Some(now) = self.wait(Some(next), false, &elapsed) {
            let missed = now.saturating_sub(next).as_secs();
            next = next
                .saturating_add(Duration::from_secs(missed))
                .saturating_add(SECOND);
            while !self.stopped() {
                match step(self) {
                    Ok(true) => {}
                    Ok(false) => break,
                    Err(error) => {
                        log(&format!("{failed}: {error}"));
                        break;
                    }
                }
            }
            if self.stopped() {
                return;
            }
        }
    }

    /// Drain immediately. Idle success waits for a request, while a failure
    /// also schedules a retry one second after the error was logged.
    pub fn work_when_woken<E: Display>(
        &self,
        failed: &str,
        elapsed: impl Fn() -> Duration,
        mut log: impl FnMut(&str),
        mut step: impl FnMut(&Worker) -> Result<bool, E>,
    ) {
        while !self.stopped() {
            let deadline = match step(self) {
                Ok(true) => continue,
                Ok(false) => None,
                Err(_) if self.stopped() => return,
                Err(error) => {
                    log(&format!("{failed}: {error}"));
                    Some(elapsed().saturating_add(SECOND))
                }
            };
            if self.wait(deadline, true, &elapsed).is_none() {
                return;
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::cell::Cell;

    #[test]
    fn periodic_drains_and_retries_on_aligned_ticks() {
        let worker = Worker::default();
        let ticks = Cell::new(0usize);
        let now = Cell::new(0);
        let mut seen = vec![];
        let mut logs = vec![];
        worker.wake(); // Not a trigger for a periodic loop.
        worker.work_every_second(
            "step failed",
            || {
                let t = [0, 1, 4, 5][ticks.get()];
                ticks.set(ticks.get() + 1);
                now.set(t);
                Duration::from_secs(t)
            },
            |line| logs.push(line.to_owned()),
            |worker| {
                seen.push(now.get());
                match seen.len() {
                    1 => Ok(true),
                    2 => Ok(false),
                    3 => Err("retry"),
                    _ => {
                        worker.stop();
                        Err("final")
                    }
                }
            },
        );
        assert_eq!(seen, [1, 1, 4, 5]);
        assert_eq!(logs, ["step failed: retry", "step failed: final"]);
    }

    #[test]
    fn wake_coalesces_before_wait_and_failure_retries_after_one_second() {
        let worker = Worker::default();
        let now = Cell::new(0);
        let mut steps = vec![];
        let mut logs = vec![];
        worker.work_when_woken(
            "problem",
            || {
                let t = now.get();
                now.set(t + 1);
                Duration::from_secs(t)
            },
            |line| logs.push(line.to_owned()),
            |worker| {
                steps.push(now.get());
                match steps.len() {
                    1 => {
                        worker.wake();
                        worker.wake();
                        Ok(true)
                    }
                    2 => Ok(false),
                    3 => Err("again"),
                    _ => {
                        worker.stop();
                        Err("cancelled")
                    }
                }
            },
        );
        assert_eq!(steps, [0, 0, 0, 2]);
        assert_eq!(logs, ["problem: again"]);
    }

    #[test]
    fn pending_notification_interrupts_retry() {
        let worker = Worker::default();
        let reads = Cell::new(0);
        let mut attempts = 0;
        worker.work_when_woken(
            "step",
            || {
                reads.set(reads.get() + 1);
                assert!(reads.get() <= 2);
                Duration::ZERO
            },
            |line| assert_eq!(line, "step: busy"),
            |worker| {
                attempts += 1;
                if attempts == 1 {
                    worker.wake();
                    Err("busy")
                } else {
                    worker.stop();
                    Ok(false)
                }
            },
        );
        assert_eq!(attempts, 2);
    }

    #[test]
    #[expect(
        clippy::disallowed_methods,
        reason = "Exercise stop and wake across a scoped native test thread"
    )]
    fn stop_interrupts_sleep_and_blocks_future_steps() {
        let worker = Worker::default();
        let (send, recv) = std::sync::mpsc::channel();
        std::thread::scope(|scope| {
            scope.spawn(|| {
                worker.work_when_woken(
                    "idle",
                    || Duration::ZERO,
                    |_| panic!(),
                    |_| {
                        send.send(()).unwrap();
                        Ok::<_, String>(false)
                    },
                );
            });
            let first = recv.recv_timeout(Duration::from_secs(3));
            worker.wake();
            let second = recv.recv_timeout(Duration::from_secs(3));
            worker.stop();
            first.unwrap();
            second.unwrap();
        });
        worker.wake();
        worker.work_when_woken(
            "closed",
            || Duration::ZERO,
            |_| panic!(),
            |_| -> Result<bool, String> { panic!() },
        );
        assert!(worker.stopped());
    }
}
