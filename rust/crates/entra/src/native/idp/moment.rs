//! Points in time in nanoseconds since 1970, as SAML documents write them.
use crate::Host;
use std::time::Duration;
use time::{Date, Month, OffsetDateTime};

pub type Nanos = i128;
const MILLISECOND: Nanos = 1_000_000;
pub const SECOND: Nanos = 1_000_000_000;

pub fn span(duration: Duration) -> Nanos {
    Nanos::try_from(duration.as_nanos()).unwrap_or(Nanos::MAX)
}

pub fn now(host: &Host) -> Nanos {
    host.unix_nanos()
}

fn utc(at: Nanos) -> OffsetDateTime {
    const YEAR_0: i64 = -62_167_219_200;
    const YEAR_9999: i64 = 253_402_300_799;
    let seconds = at.div_euclid(SECOND).clamp(YEAR_0.into(), YEAR_9999.into());
    i64::try_from(seconds)
        .ok()
        .and_then(|s| OffsetDateTime::from_unix_timestamp(s).ok())
        .unwrap_or(OffsetDateTime::UNIX_EPOCH)
}

/// UTC in whole seconds.
pub fn seconds(at: Nanos) -> String {
    let t = utc(at);
    format!(
        "{:04}-{:02}-{:02}T{:02}:{:02}:{:02}Z",
        t.year(),
        u8::from(t.month()),
        t.day(),
        t.hour(),
        t.minute(),
        t.second()
    )
}

/// UTC in milliseconds without trailing zeros. What is finer is dropped.
pub fn milliseconds(at: Nanos) -> String {
    let mut text = seconds(at);
    let fraction = at.rem_euclid(SECOND) / MILLISECOND;
    if fraction != 0 {
        text.pop();
        text += format!(".{fraction:03}").trim_end_matches('0');
        text.push('Z');
    }
    text
}

/// The nearest millisecond.
pub fn rounded(at: Nanos) -> Nanos {
    (at + MILLISECOND / 2).div_euclid(MILLISECOND) * MILLISECOND
}

/// Reads the time of a request to the nearest millisecond. Service providers
/// write one digit hours, a decimal comma and times without a zone, too.
pub fn read(text: &str) -> Option<Nanos> {
    let mut rest = text.as_bytes();
    let year = number(&mut rest, 4)?;
    mark(&mut rest, b'-')?;
    let month = number(&mut rest, 2)?;
    mark(&mut rest, b'-')?;
    let day = number(&mut rest, 2)?;
    mark(&mut rest, b'T')?;
    let hour = number(&mut rest, 2).or_else(|| number(&mut rest, 1))?;
    mark(&mut rest, b':')?;
    let minute = number(&mut rest, 2)?;
    mark(&mut rest, b':')?;
    let second = number(&mut rest, 2)?;
    if hour > 23 || minute > 59 || second > 59 {
        return None;
    }
    let date = Date::from_calendar_date(
        i32::try_from(year).ok()?,
        Month::try_from(u8::try_from(month).ok()?).ok()?,
        u8::try_from(day).ok()?,
    )
    .ok()?;
    let mut nanos = 0;
    if let [b'.' | b',', digit, ..] = rest
        && digit.is_ascii_digit()
    {
        let digits = rest[1..].iter().take_while(|b| b.is_ascii_digit()).count();
        for place in 0..9 {
            let digit = rest[1..=digits].get(place).map_or(0, |b| b - b'0');
            nanos = nanos * 10 + Nanos::from(digit);
        }
        rest = &rest[1 + digits..];
    }
    let offset = match rest {
        [] | [b'Z'] => 0,
        [sign @ (b'+' | b'-'), zone @ ..] => {
            let mut zone = zone;
            let hours = number(&mut zone, 2)?;
            mark(&mut zone, b':')?;
            let minutes = number(&mut zone, 2)?;
            if hours > 24 || minutes > 60 || !zone.is_empty() {
                return None;
            }
            (hours * 60 + minutes) * 60 * if *sign == b'-' { -1 } else { 1 }
        }
        _ => return None,
    };
    let days = i64::from(date.to_julian_day()) - 2_440_588;
    let seconds = days * 86_400 + hour * 3600 + minute * 60 + second - offset;
    Some(rounded(Nanos::from(seconds) * SECOND + nanos))
}

fn mark(rest: &mut &[u8], expected: u8) -> Option<()> {
    *rest = rest.strip_prefix(&[expected])?;
    Some(())
}

fn number(rest: &mut &[u8], digits: usize) -> Option<i64> {
    let (head, tail) = rest.split_at_checked(digits)?;
    let value = head.iter().try_fold(0, |sum, b| {
        b.is_ascii_digit().then(|| sum * 10 + i64::from(b - b'0'))
    })?;
    *rest = tail;
    Some(value)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn times_are_read_and_written_as_service_providers_do() {
        let noon = read("2026-02-28T12:00:00Z").unwrap();
        assert_eq!(milliseconds(noon), "2026-02-28T12:00:00Z");
        assert_eq!(milliseconds(noon + 120_999_999), "2026-02-28T12:00:00.12Z");
        assert_eq!(seconds(noon + SECOND - 1), "2026-02-28T12:00:00Z");
        for same in [
            "2026-02-28T12:00:00",
            "2026-02-28T12:00:00.0004999Z",
            "2026-02-28T11:59:59,9995Z",
            "2026-02-28T21:30:00+09:30",
            "2026-02-27T12:00:00-24:00",
        ] {
            assert_eq!(read(same), Some(noon), "{same}");
        }
        assert_eq!(read("2026-02-28T1:00:00Z"), Some(noon - 11 * 3600 * SECOND));
        for wrong in [
            "",
            "2026-02-29T12:00:00Z",
            "2026-02-28T24:00:00Z",
            "2026-02-28T12:00:60Z",
            "2026-02-28T12:00:00z",
            "2026-02-28T12:00:00.Z",
            "2026-02-28T12:00:00+0900",
            "2026-02-28 12:00:00Z",
            "2026-2-28T12:00:00Z",
        ] {
            assert_eq!(read(wrong), None, "{wrong}");
        }
    }
}
