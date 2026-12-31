use super::{Raw, Row};
use time::OffsetDateTime;

pub(super) fn ses_domain(name: &str) -> bool {
    name.ends_with(".test")
        && name.len() + "._domainkey.".len() + 32 <= 253
        && name.split('.').all(|s| {
            (1..=63).contains(&s.len())
                && !s.starts_with('-')
                && !s.ends_with('-')
                && s.bytes()
                    .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
        })
}

pub(super) fn ecs(row: &Row, now: OffsetDateTime) -> bool {
    let now = now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
    let millis = |key: &str| match row.document.get(key) {
        Some(Raw::Number(n)) => n.parse::<i64>().unwrap_or_default(),
        _ => 0,
    };
    let retired = match row.kind.as_str() {
        "task" => {
            let stop = millis("_stopMS");
            if stop != 0 {
                stop
            } else {
                let fail = millis("_failMS");
                if fail == 0 || now < fail {
                    return true;
                }
                fail
            }
        }
        "service" if matches!(row.document.get("status"),Some(Raw::String(s)) if s=="INACTIVE") => {
            millis("_inactiveMS")
        }
        _ => return true,
    };
    now < retired.wrapping_add(3_600_000)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn retention_excludes_boundary_and_prefers_explicit_stop() {
        let mut row = Row {
            kind: "task".into(),
            ..Row::default()
        };
        row.document
            .insert("_failMS".into(), Raw::Number("1".into()));
        let boundary = OffsetDateTime::UNIX_EPOCH + time::Duration::milliseconds(3_600_001);
        assert!(ecs(&row, boundary - time::Duration::milliseconds(1)));
        assert!(!ecs(&row, boundary));
        row.document
            .insert("_stopMS".into(), Raw::Number("2".into()));
        assert!(ecs(&row, boundary));
        row.kind = "service".into();
        row.document
            .insert("_inactiveMS".into(), Raw::Number("1".into()));
        assert!(ecs(&row, boundary));
        row.document
            .insert("status".into(), Raw::String("INACTIVE".into()));
        assert!(!ecs(&row, boundary));
    }
}
