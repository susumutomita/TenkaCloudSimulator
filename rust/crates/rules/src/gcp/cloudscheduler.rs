//! Cloud Scheduler job decisions. The adapter supplies the next cron instant
//! and a checked target. All persisted timestamps are Unix milliseconds.
use core::time::Duration;

#[derive(Debug, Default, Clone, Copy)]
pub struct RetryConfig {
    pub count: i64,
    pub max_retry: Option<Duration>,
    pub min_backoff: Option<Duration>,
    pub max_backoff: Option<Duration>,
    pub max_doublings: Option<i64>,
}

impl RetryConfig {
    pub fn normalize(mut self) -> Result<Self, &'static str> {
        self.max_retry.get_or_insert(Duration::ZERO);
        self.min_backoff.get_or_insert(Duration::from_secs(5));
        self.max_backoff.get_or_insert(Duration::from_secs(3600));
        self.max_doublings.get_or_insert(5);
        if !(0..=5).contains(&self.count) {
            return Err("Job.retryConfig.retryCount must be from 0 to 5.");
        }
        if self.max_doublings < Some(0) {
            return Err("Job.retryConfig.maxDoublings must not be negative.");
        }
        if self.min_backoff > self.max_backoff {
            return Err(
                "Job.retryConfig.minBackoffDuration must not be longer than maxBackoffDuration.",
            );
        }
        Ok(self)
    }
}

pub fn description(value: &str) -> Result<(), &'static str> {
    if value.chars().nth(500).is_some() {
        return Err("Job.description must have at most 500 characters.");
    }
    Ok(())
}

#[derive(Debug, PartialEq, Eq)]
pub enum Failure {
    Missing,
    Exists,
    Full(i64),
    AlreadyPaused,
    AlreadyEnabled,
    ConcurrentUpdate,
}

pub fn can_create(count: i64, taken: bool) -> Result<(), Failure> {
    if taken {
        Err(Failure::Exists)
    } else if count >= 100 {
        Err(Failure::Full(count))
    } else {
        Ok(())
    }
}

#[derive(Default, Debug, Clone, Copy)]
pub struct Lifecycle {
    pub updated: i64,
    pub paused: bool,
    pub forced: bool,
    pub next: i64,
    pub due: i64,
    pub started: i64,
    pub attempt: i64,
    pub tries: i64,
    pub retries: i64,
}

impl Lifecycle {
    pub fn new(now: i64, next: i64) -> Self {
        Self {
            updated: now,
            ..Self::default()
        }
        .plan(next)
    }

    fn plan(mut self, next: i64) -> Self {
        self.next = next;
        if !self.forced {
            self.due = next;
        }
        self.started = 0;
        self.tries = 0;
        self.retries = 0;
        self.attempt = self.attempt.wrapping_add(1);
        self
    }

    pub fn set_paused(mut self, paused: bool, next: i64) -> Result<Self, Failure> {
        if self.paused == paused {
            return Err(if paused {
                Failure::AlreadyPaused
            } else {
                Failure::AlreadyEnabled
            });
        }
        self.paused = paused;
        Ok(self.plan(next))
    }

    pub fn patch(mut self, expected: i64, now: i64, next: i64) -> Result<Self, Failure> {
        if self.updated != expected {
            return Err(Failure::ConcurrentUpdate);
        }
        self.updated = now.max(self.updated.wrapping_add(1));
        Ok(self.plan(next))
    }

    pub fn state(&self) -> &'static str {
        if self.paused { "PAUSED" } else { "ENABLED" }
    }

    pub fn schedule_time(&self) -> Option<i64> {
        (!self.paused || self.forced || self.started != 0).then_some(self.due)
    }
}
