//! Shared Cloud Tasks and Scheduler delay after a failed attempt.
use core::{num::NonZeroU32, time::Duration};

pub struct Backoff {
    pub min: Duration,
    pub max: Duration,
    pub doublings: u32,
}

impl Backoff {
    pub fn after(&self, attempt: NonZeroU32) -> Duration {
        let n = attempt.get();
        let shift = (n - 1).min(self.doublings);
        let factor = 1u128.checked_shl(shift).unwrap_or(u128::MAX);
        let linear = n.saturating_sub(self.doublings).max(1);
        let ns = self
            .min
            .as_nanos()
            .max(1)
            .saturating_mul(factor)
            .saturating_mul(u128::from(linear));
        Duration::from_nanos(
            ns.min(self.max.as_nanos())
                .clamp(100_000_000, i64::MAX as u128) as u64,
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn exponential_then_linear_then_capped() {
        let mut b = Backoff {
            min: Duration::from_secs(10),
            max: Duration::from_secs(300),
            doublings: 3,
        };
        for (n, want) in (1..).zip([10, 20, 40, 80, 160, 240, 300, 300]) {
            assert_eq!(
                b.after(NonZeroU32::new(n).unwrap()),
                Duration::from_secs(want)
            );
        }
        b.doublings = 5000;
        assert_eq!(b.after(NonZeroU32::MAX), b.max);
        b.max = Duration::ZERO;
        assert_eq!(b.after(NonZeroU32::MAX), Duration::from_millis(100));
    }
}
