//! Defaults apply only to missing rows. Existing authorities and counters
//! survive restarts, including catalogs with an unknown creation date.
pub(crate) mod base64;
pub mod iam;
pub mod repost;

pub const ACCOUNT: &str = "000000000000";
pub const PROFILE: &str = "Local simulator account";
pub const NEXT_SEQUENCE: i64 = 1;
pub const FSX_START: (i64, i64, i64) = (0, 0, 16);
pub const VIDEO_START_MS: i64 = 1;
pub const REGIONS: &[&str] = &["us-east-1", "us-west-2", "ap-northeast-1", "eu-west-1"];
pub const KEY_BYTES: usize = 32;
/// net/url.ParseQuery counts every field, including empty ones.
pub const MAX_QUERY_FIELDS: usize = 10_000;

pub fn audit_cursor(last_event: Option<i64>) -> i64 {
    last_event.unwrap_or(0)
}

pub enum Authority {
    Secrets,
    Logs,
    Scaling,
    Kinesis,
}

impl Authority {
    pub fn verify(&self, bytes: i64) -> Result<(), &'static str> {
        if bytes == KEY_BYTES as i64 {
            return Ok(());
        }
        Err(match self {
            Self::Secrets => "invalid secret cursor state",
            Self::Logs => "invalid persisted Logs cursor key",
            Self::Scaling => "invalid Application Auto Scaling page key",
            Self::Kinesis => "invalid Kinesis iterator authority",
        })
    }
}

pub fn needs_alarm_key(saved: Option<&str>) -> Result<bool, &'static str> {
    match saved {
        None => Ok(true),
        Some(key) if key.len() == 2 * KEY_BYTES && key.bytes().all(|b| b.is_ascii_hexdigit()) => {
            Ok(false)
        }
        Some(_) => Err("invalid alarm cursor authority"),
    }
}

#[test]
fn existing_authorities_are_checked_not_replaced() {
    assert_eq!(needs_alarm_key(None), Ok(true));
    assert_eq!(needs_alarm_key(Some(&"Ab".repeat(32))), Ok(false));
    assert!(needs_alarm_key(Some(&"Ab".repeat(31))).is_err());
    assert!(needs_alarm_key(Some(&"gg".repeat(32))).is_err());
    for service in [
        Authority::Secrets,
        Authority::Logs,
        Authority::Scaling,
        Authority::Kinesis,
    ] {
        assert!(service.verify(32).is_ok());
        assert!(service.verify(31).is_err());
        assert!(service.verify(33).is_err());
    }
}
