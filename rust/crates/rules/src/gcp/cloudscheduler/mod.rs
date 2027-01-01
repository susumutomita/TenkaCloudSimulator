//! Cloud Scheduler: when a job runs, and what a change or the end of an attempt
//! does to its plan. Points in time are in milliseconds, spans in nanoseconds.
use super::retry::{Backoff, SECOND};
pub mod cron;
pub mod zone;
use cron::Cron;

pub const MAX_JOBS: i64 = 100;
const MAX_DESCRIPTION: usize = 500; // characters, documented

pub fn is_job(id: &str) -> bool {
    (1..=500).contains(&id.len())
        && id
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_'))
}

pub fn description(text: &str) -> Result<(), &'static str> {
    if text.chars().nth(MAX_DESCRIPTION).is_some() {
        return Err("Job.description must have at most 500 characters.");
    }
    Ok(())
}

/// The further limits of an App Engine target.
pub fn app_engine(method: &str, deadline: Option<i64>) -> Result<(), &'static str> {
    if matches!(method, "PATCH" | "OPTIONS") {
        return Err("Job.appEngineHttpTarget.httpMethod must not be PATCH or OPTIONS.");
    }
    let allowed = 15 * SECOND..=(86_400 + 15) * SECOND;
    if deadline.is_some_and(|d| d != 0 && !allowed.contains(&d)) {
        return Err("Job.attemptDeadline must be from 15 seconds to 24 hours and 15 seconds.");
    }
    Ok(())
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Retry {
    pub count: i64,
    pub limit: i64,
    pub backoff: Backoff,
}

impl Retry {
    /// What a configuration stands for.
    pub fn new(
        count: i64,
        limit: Option<i64>,
        min: Option<i64>,
        max: Option<i64>,
        doublings: Option<i64>,
    ) -> Result<Self, &'static str> {
        let backoff = Backoff {
            min: min.unwrap_or(5 * SECOND),
            max: max.unwrap_or(3600 * SECOND),
            doublings: doublings.unwrap_or(5),
        };
        if !(0..=5).contains(&count) {
            return Err("Job.retryConfig.retryCount must be from 0 to 5.");
        }
        if backoff.doublings < 0 {
            return Err("Job.retryConfig.maxDoublings must not be negative.");
        }
        if backoff.min > backoff.max {
            return Err(
                "Job.retryConfig.minBackoffDuration must not be longer than maxBackoffDuration.",
            );
        }
        Ok(Self {
            count,
            limit: limit.unwrap_or(0),
            backoff,
        })
    }
}

/// How an attempt ended.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum End {
    Success,
    Failure,
    /// App Engine itself was not ready: the attempt does not count.
    Unready,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Plan {
    pub updated: i64,
    pub paused: bool,
    /// Whether a caller asked for a run that has not begun.
    pub forced: bool,
    /// The next time of the schedule, and that of the next attempt.
    pub next: i64,
    pub due: i64,
    /// The time for which the execution is, and when it began: 0 between
    /// executions. A paused job has one only when a caller asked for it.
    pub planned: i64,
    pub started: i64,
    /// Counts all changes of the plan, so that the end of an older attempt does
    /// not undo a newer one.
    pub attempt: i64,
    pub tries: i64,
    pub retries: i64,
    pub last: i64,
}

impl Plan {
    /// Forgets the execution that is under way and waits for the next time of
    /// the schedule. A run that was asked for and has not begun still comes
    /// first.
    pub fn renew(&mut self, cron: &Cron, now: i64) {
        self.next = cron.next_or_end(now);
        (self.started, self.tries, self.retries) = (0, 0, 0);
        if !self.forced {
            self.due = self.next;
        }
        self.attempt += 1;
    }

    pub fn pause(&mut self, paused: bool, cron: &Cron, now: i64) -> Result<(), &'static str> {
        if self.paused == paused {
            return Err(if paused {
                "The job is in the state PAUSED."
            } else {
                "The job is in the state ENABLED."
            });
        }
        self.paused = paused;
        self.renew(cron, now);
        Ok(())
    }

    /// The job has another specification.
    pub fn change(&mut self, cron: &Cron, now: i64) {
        self.updated = now.max(self.updated + 1);
        self.renew(cron, now);
    }

    /// Starts an execution now, also of a job that is paused.
    pub fn run(&mut self, now: i64) {
        (self.forced, self.due) = (true, now);
    }

    /// When the next attempt is, None for a job that waits for its caller.
    pub fn scheduled(&self) -> Option<i64> {
        (!self.paused || self.forced || self.started != 0).then_some(self.due)
    }

    /// Skips the times that passed while the simulator was stopped. An execution
    /// that the stop interrupted, or that a caller asked for, goes on.
    pub fn resume(&mut self, cron: &Cron, now: i64) {
        if self.started == 0 && !self.forced {
            self.renew(cron, now);
        } else {
            self.next = cron.next_or_end(now);
        }
    }

    /// Begins an attempt of a job that is due.
    pub fn attempt(&mut self, cron: &Cron, now: i64) {
        if self.forced || self.started == 0 {
            (self.started, self.planned) = (now, self.due);
            (self.tries, self.retries) = (0, 0);
            // A run that was asked for leaves the schedule as it is.
            if self.next <= now {
                self.next = cron.next_or_end(now);
            }
            self.forced = false;
        }
        self.last = now;
        self.tries += 1;
        self.attempt += 1;
    }

    /// Plans a retry or the next execution after an attempt. now is in
    /// nanoseconds.
    pub fn finish(&mut self, retry: &Retry, end: End, now: i128) {
        let again = self.retry(retry, end, now);
        if again.is_none() {
            self.started = 0;
        }
        // A run that was asked for meanwhile comes first.
        if !self.forced {
            self.due = again.unwrap_or(self.next);
        }
    }

    /// The time of the next attempt of the execution. An execution ends before
    /// the next one begins.
    fn retry(&mut self, retry: &Retry, end: End, now: i128) -> Option<i64> {
        let passed = now - i128::from(self.started) * 1_000_000;
        let over = self.retries >= retry.count && passed >= i128::from(retry.limit);
        match end {
            End::Success => return None,
            End::Failure if over => return None,
            End::Failure => self.retries += 1,
            End::Unready => {}
        }
        let again = now + i128::from(retry.backoff.after(self.tries));
        let again = again.div_euclid(1_000_000) as i64;
        (again < self.next).then_some(again)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use cron::{Schedule, Wrong};
    use zone::{Zone, days};

    fn at(text: &str) -> i64 {
        let n = |range: core::ops::Range<usize>| text[range].parse::<i64>().unwrap();
        let day = days(n(0..4), n(5..7), n(8..10));
        (day * 86_400 + n(11..13) * 3600 + n(14..16) * 60) * 1000
    }

    /// A zone whose clocks follow one rule in all years.
    fn zone(rule: &str) -> Zone {
        let mut file = alloc::vec::Vec::new();
        for _ in 0..2 {
            file.extend(b"TZif2");
            file.extend([0; 15 + 24]);
        }
        file[44 + 39] = 1;
        file.extend([0; 6]);
        file.extend(alloc::format!("\n{rule}\n").bytes());
        Zone::read(&file).unwrap()
    }

    #[test]
    fn a_schedule_follows_the_clocks_of_its_zone() {
        let tokyo = "JST-9";
        let york = "EST5EDT,M3.2.0,M11.1.0";
        let sao_paulo = "<-03>3<-02>,M11.1.0/0,M2.3.0/0";
        let chatham = "<+1245>-12:45<+1345>,M9.5.0/2:45,M4.1.0/3:45";
        let lord_howe = "<+1030>-10:30<+11>-11,M10.1.0/2,M4.1.0/2";
        for (schedule, rule, after, want) in [
            (
                "*/20 * * * *",
                "UTC0",
                "2026-01-02T03:20",
                "2026-01-02T03:40",
            ),
            (
                "0 0-12/2 * * *",
                "UTC0",
                "2026-01-02T12:00",
                "2026-01-03T00:00",
            ),
            (
                "30 9 * * MON-FRI",
                tokyo,
                "2026-01-02T00:30",
                "2026-01-05T00:30",
            ),
            // One of two restricted days is enough.
            (
                "0 0 1 * SAT",
                "UTC0",
                "2026-01-31T00:00",
                "2026-02-01T00:00",
            ),
            (
                "0 0 */10 * 1",
                "UTC0",
                "2026-01-02T00:00",
                "2026-01-05T00:00",
            ),
            ("0 0 * * 7", "UTC0", "2026-01-01T00:00", "2026-01-04T00:00"),
            (
                "0 0 1 JAN,APR,JUL,OCT *",
                "UTC0",
                "2026-01-02T00:00",
                "2026-04-01T00:00",
            ),
            ("0 0 29 2 *", "UTC0", "2096-02-29T00:00", "2104-02-29T00:00"),
            // No 2:30 on the 8th, 1:30 comes twice, no midnight on the 4th.
            ("30 2 * * *", york, "2026-03-07T12:00", "2026-03-09T06:30"),
            ("30 1 * * *", york, "2026-11-01T05:30", "2026-11-01T06:30"),
            // A transition within a skipped hour can revisit a matching minute.
            (
                "45 2 * * *",
                chatham,
                "2026-04-04T13:00",
                "2026-04-04T14:00",
            ),
            (
                "45 2 * * *",
                chatham,
                "2026-04-04T14:00",
                "2026-04-05T14:00",
            ),
            // Lord Howe repeats half an hour; the two 01:45 occurrences are distinct.
            (
                "45 1 * * *",
                lord_howe,
                "2026-04-04T14:45",
                "2026-04-04T15:15",
            ),
            (
                "0 12 4 11 *",
                sao_paulo,
                "2018-11-01T00:00",
                "2018-11-04T14:00",
            ),
            ("0 0 30 2 *", "UTC0", "2026-01-01T00:00", ""),
        ] {
            let cron = Cron {
                schedule: Schedule::read(schedule).unwrap(),
                zone: zone(rule),
            };
            let want = Some(want).filter(|w| !w.is_empty()).map(at);
            assert_eq!(cron.next(at(after)).ok(), want, "{schedule} in {rule}");
        }
    }

    #[test]
    fn other_schedules_are_refused() {
        for text in ["", "* * * *", "* * * * * *", "every 5 minutes", "@daily"] {
            assert_eq!(Schedule::read(text).unwrap_err(), Wrong::Fields, "{text}");
        }
        assert_eq!(Schedule::read(&"1,".repeat(300)).unwrap_err(), Wrong::Long);
        for text in [
            "60 * * * *",
            "* 24 * * *",
            "* * 0 * *",
            "* * * 13 *",
            "* * * * 8",
            "5-5 * * * *",
            "9-3 * * * *",
            "5/10 * * * *",
            "*/0 * * * *",
            "*/60 * * * *",
            ", * * * *",
            "- * * * *",
            "+5 * * * *",
            "* * L * *",
            "* * * jan *",
            "* * * * SAT-SUN",
            "005 * * * *",
            "1-5/ * * * *",
            "*-5 * * * *",
        ] {
            let wrong = Schedule::read(text).unwrap_err();
            assert!(matches!(wrong, Wrong::Value(..)), "{text}");
        }
    }
}
