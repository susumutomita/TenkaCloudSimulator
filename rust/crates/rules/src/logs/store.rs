//! CloudWatch Logs admission decisions over one snapshot of the catalog.
use super::{valid_group, valid_stream};
use core::ops::Range;

pub const DAY: i64 = 86_400_000;
pub type Refusal = (&'static str, &'static str);
pub const MISSING: Refusal = (
    "ResourceNotFoundException",
    "The log group or stream does not exist in this region.",
);
const QUOTA: &str = "LimitExceededException";
const DUPLICATE: &str = "ResourceAlreadyExistsException";

pub fn retention(days: i64) -> Result<(), &'static str> {
    match days {
        1 | 3 | 5 | 7 | 14 | 30 | 60 | 90 | 120 | 150 | 180 | 365 | 400 | 545 | 731 | 1096
        | 1827 | 2192 | 2557 | 2922 | 3288 | 3653 => Ok(()),
        _ => Err(
            "The retention in days must be one of 1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288 and 3653.",
        ),
    }
}

pub fn names(group: &str, stream: Option<&str>, creating: bool) -> Result<(), &'static str> {
    if let Some(stream) = stream {
        if !valid_group(group) || !valid_stream(stream) {
            return Err("Invalid log group or stream name.");
        }
    } else if creating {
        if !valid_group(group) || group.starts_with("aws/") {
            return Err("Use a 1–512 character log group name; aws/ is reserved.");
        }
    } else if !valid_group(group) {
        return Err("Invalid log group name.");
    }
    Ok(())
}

#[derive(Debug)]
pub struct Catalog {
    pub group_exists: bool,
    pub stream_exists: bool,
    pub group_count: i64,
    pub stream_count: i64,
}

impl Catalog {
    pub fn admit(&self, stream: bool) -> Result<(), Refusal> {
        match stream {
            true if !self.group_exists => Err(MISSING),
            true if self.stream_exists => Err((DUPLICATE, "Log stream already exists.")),
            true if self.stream_count >= 1000 => {
                Err((QUOTA, "Simulator limit: 1000 log streams per database."))
            }
            false if self.group_exists => Err((DUPLICATE, "Log group already exists.")),
            false if self.group_count >= 100 => {
                Err((QUOTA, "Simulator limit: 100 log groups per database."))
            }
            _ => Ok(()),
        }
    }
}

#[derive(Debug)]
pub struct Plan {
    pub accepted: Range<usize>,
    pub old: usize,
    pub bytes: i64,
}

impl Plan {
    pub fn capacity(&self, count: i64, stored: i64) -> Result<(), Refusal> {
        if count > 100_000 - self.accepted.len() as i64 || stored > (64 << 20) - self.bytes {
            return Err((
                QUOTA,
                "Simulator event storage limit: 100000 events or 64 MiB per database.",
            ));
        }
        Ok(())
    }
}

/// Caller retains the immutable input. Reject malformed events before
/// applying any time cutoffs, even when the whole batch will be outside them.
pub fn plan<T>(
    events: &[T],
    timestamp: impl Fn(&T) -> i64,
    message: impl Fn(&T) -> &str,
    now: i64,
    days: Option<i64>,
) -> Result<Plan, &'static str> {
    if !(1..=10_000).contains(&events.len()) {
        return Err("A batch requires 1–10000 events.");
    }
    let mut payload = 0;
    let mut prev = 0;
    for event in events {
        let time = timestamp(event);
        let text = message(event);
        if time < 0 || text.is_empty() {
            return Err("Events require a nonnegative timestamp and nonempty UTF-8 message.");
        }
        payload += text.len() + 26;
        if payload > 1_048_576 {
            return Err("Batch exceeds 1048576 bytes including 26 bytes per event.");
        }
        if time < prev {
            return Err("Batch events must be in chronological order.");
        }
        prev = time;
    }
    let kept = days.map_or(0, |d| now.wrapping_sub(d.wrapping_mul(DAY)));
    let old = events.partition_point(|e| timestamp(e) < now.wrapping_sub(14 * DAY));
    let first = old + events[old..].partition_point(|e| timestamp(e) < kept);
    let end =
        first + events[first..].partition_point(|e| timestamp(e) <= now.wrapping_add(7_200_000));
    if end > first && timestamp(&events[end - 1]) - timestamp(&events[first]) > DAY {
        return Err("Accepted events may span at most 24 hours.");
    }
    let bytes = events[first..end]
        .iter()
        .map(|e| message(e).len() as i64)
        .sum();
    Ok(Plan {
        accepted: first..end,
        old,
        bytes,
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn catalog_checks_parent_and_duplicate_before_global_limits() {
        let mut cat = Catalog {
            group_exists: false,
            stream_exists: false,
            group_count: 100,
            stream_count: 1000,
        };
        assert_eq!(cat.admit(true), Err(MISSING));
        assert_eq!(cat.admit(false).unwrap_err().0, QUOTA);
        cat.group_exists = true;
        assert_eq!(cat.admit(true).unwrap_err().0, QUOTA);
        cat.stream_exists = true;
        assert_eq!(cat.admit(true).unwrap_err().0, DUPLICATE);
        assert_eq!(cat.admit(false).unwrap_err().0, DUPLICATE);
    }
    #[test]
    fn payload_span_and_storage_limits() {
        let now = 20 * DAY;
        let batch = [now - DAY, now];
        let p = plan(&batch, |v| *v, |_| "中", now, None).unwrap();
        assert!(p.capacity(99998, (64 << 20) - 6).is_ok());
        assert!(p.capacity(99999, 0).is_err());
        assert!(p.capacity(0, (64 << 20) - 5).is_err());
        assert!(plan(&[now - DAY - 1, now], |v| *v, |_| "a", now, None).is_err());
        assert!(plan(&[now, now - 1], |v| *v, |_| "a", now, None).is_err());
        let big = "a".repeat(1048576 - 25);
        assert!(plan(&[big.as_str()], |_| now, |v| *v, now, None).is_err());
        assert!(plan(&[&big[1..]], |_| now, |v| *v, now, None).is_ok());
    }

    #[test]
    fn equal_timestamps_and_both_time_boundaries_are_inclusive() {
        let now = 20 * DAY;
        let oldest = now - 14 * DAY;
        let newest = now + 7_200_000;
        for (time, accepted) in [
            (oldest - 1, false),
            (oldest, true),
            (newest, true),
            (newest + 1, false),
        ] {
            let times = alloc::vec![time;10_001];
            assert!(plan(&times, |v| *v, |_| "x", now, None).is_err());
            let p = plan(&times[..10_000], |v| *v, |_| "x", now, None).unwrap();
            assert_eq!(p.accepted.len(), if accepted { 10_000 } else { 0 });
        }
    }
}
