//! SQLite stores timestamps in UTC with Go's RFC3339Nano formatting.
//! A four-digit local year may become -0001 or 10000 after an offset.
//! Go prints at least four year digits, with the sign outside that width.
use std::fmt::Write;
use time::{OffsetDateTime, UtcOffset};

pub(super) fn format(t: OffsetDateTime) -> String {
    let t = t.to_offset(UtcOffset::UTC);
    let sign = if t.year() < 0 { "-" } else { "" };
    let mut s = format!(
        "{sign}{:04}-{:02}-{:02}T{:02}:{:02}:{:02}",
        t.year().unsigned_abs(),
        u8::from(t.month()),
        t.day(),
        t.hour(),
        t.minute(),
        t.second()
    );
    if t.nanosecond() != 0 {
        write!(s, ".{:09}", t.nanosecond()).unwrap();
        s.truncate(s.trim_end_matches('0').len());
    }
    s.push('Z');
    s
}

#[cfg(test)]
mod tests {
    use super::super::{Raw, Shape, scalar};

    #[test]
    fn canonical_timestamp_storage_across_utc_year_boundaries() {
        let shape: Shape = serde_json::from_str(r#"{"type":"timestamp"}"#).unwrap();
        for (input, stored) in [
            ("0000-01-01T00:00:00+01:00", "-0001-12-31T23:00:00Z"),
            (
                "0000-02-29T00:00:00.000000001Z",
                "0000-02-29T00:00:00.000000001Z",
            ),
            (
                "9999-12-31T23:00:00.123400000-01:00",
                "10000-01-01T00:00:00.1234Z",
            ),
            ("2000-01-01T01:02:03.000000000+0100", "2000-01-01T00:02:03Z"),
            (
                "2025-12-31T23:59:59.9999999999Z",
                "2025-12-31T23:59:59.999999999Z",
            ),
        ] {
            let t = scalar::scalar(&shape, &Raw::String(input.into()), "When").unwrap();
            assert_eq!(t.stored().unwrap(), Raw::String(stored.into()), "{input}");
        }
    }
}
