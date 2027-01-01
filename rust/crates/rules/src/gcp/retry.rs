//! The waits between attempts, which Cloud Tasks and Cloud Scheduler describe
//! in the same words. All spans are in nanoseconds.

pub const SECOND: i64 = 1_000_000_000;

/// A wait that begins at min, doubles some times and then grows by the same
/// amount each time, up to max.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Backoff {
    pub min: i64,
    pub max: i64,
    pub doublings: i64,
}

/// The shortest wait. A resource without a backoff leaves room for other work.
const LEAST: i64 = SECOND / 10;

impl Backoff {
    /// The wait after so many attempts.
    pub fn after(&self, attempts: i64) -> i64 {
        // More doublings than this pass every span.
        let doubled = (attempts - 1).min(self.doublings).clamp(0, 63) as u32;
        let linear = attempts.saturating_sub(self.doublings).max(1);
        let wait = (i128::from(self.min.max(1)) << doubled).saturating_mul(i128::from(linear));
        (wait.min(i128::from(self.max)) as i64).max(LEAST)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn exponential_then_linear_then_capped() {
        // The example of maxDoublings in the references of both services.
        let mut b = Backoff {
            min: 10 * SECOND,
            max: 300 * SECOND,
            doublings: 3,
        };
        for (n, want) in (1..).zip([10, 20, 40, 80, 160, 240, 300, 300]) {
            assert_eq!(b.after(n), want * SECOND);
        }
        b.doublings = 5000;
        assert_eq!(b.after(4000), b.max);
        b.max = 0;
        assert_eq!(b.after(4000), LEAST);
    }
}
