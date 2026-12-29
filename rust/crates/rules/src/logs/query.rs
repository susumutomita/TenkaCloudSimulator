//! Validation and continuation rules for the three CloudWatch Logs reads.
use super::{valid_group, valid_stream};
type Result<T> = core::result::Result<T, &'static str>;

pub fn limit(value: Option<i64>) -> Result<usize> {
    let n = value.unwrap_or(50);
    if !(1..=50).contains(&n) {
        return Err("limit must be between 1 and 50.");
    }
    Ok(n as usize)
}
pub fn streams(
    group: &str,
    prefix: &str,
    order: &str,
    n: Option<i64>,
) -> Result<(usize, &'static str)> {
    if !valid_group(group) {
        return Err("Invalid log group name.");
    }
    let n = limit(n)?;
    let order = match order {
        "" | "LogStreamName" => "LogStreamName",
        "LastEventTime" if prefix.is_empty() => "LastEventTime",
        _ => {
            return Err(
                "Use LogStreamName or LastEventTime; a prefix cannot be combined with LastEventTime.",
            );
        }
    };
    Ok((n, order))
}
pub fn events(
    group: &str,
    stream: &str,
    start: Option<i64>,
    end: Option<i64>,
    limit: Option<i64>,
) -> Result<i64> {
    if !valid_group(group) || !valid_stream(stream) {
        return Err("Invalid log group or stream name.");
    }
    let n = limit.unwrap_or(10000);
    if !(1..=10000).contains(&n)
        || start.is_some_and(|s| s < 0)
        || end.is_some_and(|e| e < 0)
        || start.zip(end).is_some_and(|(s, e)| e <= s)
    {
        return Err("Use limit 1–10000 and a nonnegative startTime before exclusive endTime.");
    }
    Ok(n)
}
pub fn forward(matches_generation: bool, direction: &str, head: bool) -> Result<bool> {
    if !matches_generation || !matches!(direction, "f" | "b") {
        return Err("Pagination token belongs to another stream generation.");
    }
    if direction == "f" && !head {
        return Err("A nextForwardToken requires startFromHead=true.");
    }
    Ok(direction == "f")
}

pub fn remaining(budget: usize, len: usize) -> Option<usize> {
    budget.checked_sub(26)?.checked_sub(len)
}

pub const EVENT_BYTES: usize = 1 << 20;
pub const HEAD: (i64, i64) = (-1, 0);
pub const TAIL: (i64, i64) = (i64::MAX, i64::MAX);

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn limits_and_scopes() {
        assert_eq!(limit(None), Ok(50));
        assert!(limit(Some(51)).is_err());
        assert!(streams("g", "prefix", "LastEventTime", None).is_err());
        assert_eq!(events("g", "s", None, Some(0), None), Ok(10000));
        assert!(events("g", "s", Some(1), Some(1), None).is_err());
        assert!(forward(true, "f", false).is_err());
        assert!(forward(false, "b", true).is_err());
        assert_eq!(remaining(EVENT_BYTES, EVENT_BYTES - 26), Some(0));
        assert_eq!(remaining(EVENT_BYTES, EVENT_BYTES - 25), None);
    }
}
