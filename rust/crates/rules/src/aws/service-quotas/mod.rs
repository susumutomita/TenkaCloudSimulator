//! Account-level B2BI profile quotas. An increase creates a history record
//! without changing the capacity enforced by CreateProfile.
pub const QUOTA: &str = "L-05F6A9EF";
const DEFAULT: i64 = 5;
const CAPACITY: i64 = 1000;
const WINDOW_MS: i64 = 90 * 24 * 60 * 60 * 1000;

pub fn available(region: &str) -> bool {
    matches!(region, "us-east-1" | "us-west-2" | "eu-west-1")
}

pub fn profile_limit(applied: bool, limit: i64) -> Option<i64> {
    if applied {
        (limit != 0).then_some(limit)
    } else {
        Some(DEFAULT)
    }
}

pub fn include_profile(code: Option<&str>, level: Option<&str>) -> bool {
    code.is_none_or(|v| v == QUOTA) && level != Some("RESOURCE")
}

pub fn include_history(service: Option<&str>, level: Option<&str>) -> bool {
    service.is_none_or(|v| v == "b2bi") && level != Some("RESOURCE")
}

pub fn history_window(by_quota: bool, now_ms: i64) -> Option<(i64, i64)> {
    if by_quota {
        Some((i64::MIN, i64::MAX))
    } else {
        Some((now_ms.checked_sub(WINDOW_MS)?, now_ms))
    }
}

pub fn valid_increase(desired: f64, applied: i64) -> bool {
    desired > applied as f64
}

pub enum Refusal {
    Pending,
    Full,
}

/// The regional pending request takes precedence over the team-wide limit.
pub fn admit(count: i64, pending: bool) -> Result<(), Refusal> {
    if pending {
        Err(Refusal::Pending)
    } else if count >= CAPACITY {
        Err(Refusal::Full)
    } else {
        Ok(())
    }
}

pub fn status(support_case_allowed: Option<bool>) -> &'static str {
    if support_case_allowed == Some(false) {
        "NOT_APPROVED"
    } else {
        "PENDING"
    }
}
