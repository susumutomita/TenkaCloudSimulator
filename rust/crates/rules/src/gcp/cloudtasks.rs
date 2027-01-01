//! Cloud Tasks: what a queue may ask for, which task is next and when.
use super::retry::{Backoff, SECOND};
use alloc::{format, string::String};

/// Documented limits: https://docs.cloud.google.com/tasks/docs/quotas
const MAX_RATE: f64 = 500.0;
const MAX_CONCURRENT: i64 = 5000;
/// The longest time until a task, and the longest life of one.
pub const MAX_AHEAD_MS: i64 = 30 * 86_400_000;
pub const MAX_AGE_MS: i64 = 31 * 86_400_000;

/// Local bounds. Those of a queue keep one full queue from taking all the room.
pub const MAX_QUEUES: i64 = 50;
/// How long the name of an ended task is not free, and how many a queue keeps.
pub const NAME_WINDOW_MS: i64 = 3_600_000;
pub const MAX_NAMES: i64 = 1000;
/// The longest time without a look at the queues.
pub const IDLE_MS: i64 = 60_000;

fn is_id(id: &str, most: usize, more: &[u8]) -> bool {
    (1..=most).contains(&id.len())
        && id
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || more.contains(&b))
}
pub fn is_queue(id: &str) -> bool {
    is_id(id, 100, b"-")
}
pub fn is_task(id: &str) -> bool {
    is_id(id, 500, b"-_")
}

/// How fast a queue sends. Zero stands for the value that the service chooses.
#[derive(Debug, Clone, Copy, PartialEq)]
pub struct Limits {
    pub rate: f64,
    pub concurrent: i64,
}

impl Limits {
    pub fn checked(mut self) -> Result<Self, String> {
        if self.rate == 0.0 {
            self.rate = MAX_RATE;
        }
        if self.concurrent == 0 {
            self.concurrent = 1000;
        }
        if !(0.0..=MAX_RATE).contains(&self.rate) {
            return Err(format!(
                "Queue.rateLimits.maxDispatchesPerSecond must be at most {MAX_RATE}."
            ));
        }
        if !(0..=MAX_CONCURRENT).contains(&self.concurrent) {
            return Err(format!(
                "Queue.rateLimits.maxConcurrentDispatches must be at most {MAX_CONCURRENT}."
            ));
        }
        Ok(self)
    }

    /// The most tokens that the queue can save up.
    pub fn burst(&self) -> i64 {
        let whole = self.rate as i64;
        (whole + i64::from(self.rate > whole as f64)).min(100)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Retry {
    /// -1 is no limit.
    pub attempts: i64,
    pub limit: Option<i64>,
    pub backoff: Backoff,
}

impl Retry {
    /// What a configuration stands for. A limit of zero is none, and zero
    /// doublings are a linear backoff.
    pub fn new(
        attempts: i64,
        limit: Option<i64>,
        min: Option<i64>,
        max: Option<i64>,
        doublings: Option<i64>,
    ) -> Result<Self, &'static str> {
        let backoff = Backoff {
            min: min.unwrap_or(SECOND / 10),
            max: max.unwrap_or(3600 * SECOND),
            doublings: doublings.unwrap_or(16),
        };
        if attempts < -1 {
            return Err("Queue.retryConfig.maxAttempts must be at least -1.");
        }
        if backoff.doublings < 0 {
            return Err("Queue.retryConfig.maxDoublings must not be negative.");
        }
        if backoff.min > backoff.max {
            return Err("Queue.retryConfig.minBackoff must not be longer than maxBackoff.");
        }
        Ok(Self {
            attempts: if attempts == 0 { 100 } else { attempts },
            limit: limit.filter(|limit| *limit != 0),
            backoff,
        })
    }

    /// Whether there is no further attempt after so many in this time. Both
    /// limits have to be reached, and one that is not set does not count.
    pub fn is_over(&self, attempts: i64, passed: i64) -> bool {
        let endless = self.attempts == -1;
        !(endless && self.limit.is_none())
            && (endless || attempts >= self.attempts)
            && self.limit.is_none_or(|limit| passed >= limit)
    }
}

const MIN_DEADLINE: i64 = 15 * SECOND;
const MAX_DEADLINE: i64 = (86_400 + 15) * SECOND;

pub fn deadline(given: Option<i64>) -> Result<i64, &'static str> {
    let deadline = given.filter(|d| *d > 0).unwrap_or(600 * SECOND);
    if !(MIN_DEADLINE..=MAX_DEADLINE).contains(&deadline) {
        return Err("Task.dispatchDeadline must be from 15 seconds to 24 hours and 15 seconds.");
    }
    Ok(deadline)
}

/// What the tasks of a queue or of the whole project may take.
pub struct Room {
    pub count: i64,
    pub bytes: i64,
}
pub const QUEUE: Room = Room {
    count: 1000,
    bytes: 8 << 20,
};
pub const PROJECT: Room = Room {
    count: 5000,
    bytes: 32 << 20,
};
impl Room {
    /// Refuses a task of this size that does not fit any more.
    pub fn check(&self, name: &str, stored: &Self, size: i64) -> Result<(), String> {
        if stored.count < self.count && stored.bytes + size <= self.bytes {
            return Ok(());
        }
        Err(format!(
            "The {name} would hold more than {} tasks or {} bytes, a limit of the simulator.",
            self.count, self.bytes
        ))
    }
}

/// The tokens of a queue and when they were counted, in milliseconds. Every
/// attempt that no caller asked for takes one.
#[derive(Debug, Clone, Copy)]
pub struct Bucket {
    pub tokens: f64,
    pub refilled: i64,
}

impl Bucket {
    /// Adds the tokens since the last look, and returns the milliseconds until
    /// there is one.
    pub fn refill(&mut self, limits: &Limits, now: i64) -> i64 {
        let passed = now - self.refilled;
        if passed > 0 {
            let more = passed as f64 / 1000.0 * limits.rate;
            self.tokens = (self.tokens + more).min(limits.burst() as f64);
        }
        self.refilled = now;
        if self.tokens >= 1.0 {
            return 0;
        }
        // The slowest rates take longer than a number can say.
        let left = ((1.0 - self.tokens) / limits.rate * 1000.0).min(IDLE_MS as f64);
        let whole = left as i64;
        whole + i64::from(left > whole as f64)
    }
}

/// The place of a queue among those with a task to send: one that a caller
/// asked to run goes first, and then the queue whose last turn is longest ago.
/// So a queue full of slow tasks does not hold back the others.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Turn {
    pub forced: bool,
    pub served: i64,
}
impl Turn {
    pub fn is_before(&self, other: &Self) -> bool {
        (!self.forced, self.served) < (!other.forced, other.served)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_task_ends_when_both_limits_are_reached() {
        for (most, limit, attempts, passed, over) in [
            (3, 0, 2, 99, false),
            (3, 0, 3, 0, true),
            (-1, 0, 999, 999, false),
            (-1, 60, 1, 60, true),
            (-1, 60, 9, 59, false),
            (3, 60, 3, 59, false),
            (3, 60, 2, 60, false),
            (3, 60, 3, 60, true),
        ] {
            let retry = Retry::new(most, Some(limit), None, None, None).unwrap();
            assert_eq!(retry.is_over(attempts, passed), over, "{retry:?}");
        }
    }

    #[test]
    fn a_bucket_fills_at_its_rate() {
        let limits = |rate| {
            Limits {
                rate,
                concurrent: 0,
            }
            .checked()
            .unwrap()
        };
        let mut bucket = Bucket {
            tokens: 0.0,
            refilled: 1000,
        };
        assert_eq!(bucket.refill(&limits(0.5), 1000), 2000);
        assert_eq!(bucket.refill(&limits(0.5), 2999), 1);
        assert_eq!(bucket.refill(&limits(0.5), 3000), 0);
        bucket.refill(&limits(2.5), 100_000);
        assert_eq!(bucket.tokens, 3.0);
        bucket.tokens = 0.0;
        assert_eq!(bucket.refill(&limits(1e-300), 100_001), IDLE_MS);
        assert_eq!(limits(0.0).burst(), 100);
    }
}
