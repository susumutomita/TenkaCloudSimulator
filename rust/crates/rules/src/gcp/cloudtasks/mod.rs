//! Local limits from internal/gcp/cloudtasks/http.go.
pub const MAX_NAMES: i64 = 1000;
pub const NAME_WINDOW_MS: i64 = 3_600_000;
pub const MAX_QUEUES: i64 = 50;

#[derive(Debug, Clone, Copy)]
pub enum Limit {
    Queue,
    Project,
}

impl Limit {
    pub fn bounds(self) -> (i64, i64) {
        match self {
            Self::Queue => (1000, 8 << 20),
            Self::Project => (5000, 32 << 20),
        }
    }

    pub fn fits(self, count: i64, bytes: i64, extra: i64) -> bool {
        let (max_count, max_bytes) = self.bounds();
        count < max_count && bytes <= max_bytes - extra
    }
}

use alloc::{format, string::String};

/// Documented limits: https://docs.cloud.google.com/tasks/docs/quotas
const MAX_RATE: f64 = 500.0;
const MAX_CONCURRENT: i64 = 5000;

const SECOND: i64 = 1_000_000_000;
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Backoff {
    pub min: i64,
    pub max: i64,
    pub doublings: i64,
}
fn is_id(id: &str, most: usize, more: &[u8]) -> bool {
    (1..=most).contains(&id.len())
        && id
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || more.contains(&b))
}
pub fn is_queue(id: &str) -> bool {
    is_id(id, 100, b"-")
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
}
