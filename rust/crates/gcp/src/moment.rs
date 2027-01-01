//! Points in time as the Google APIs of the simulator read and write them.

pub const SECOND: i128 = 1_000_000_000;

/// The days from 1970-01-01 to a date of the Gregorian calendar.
fn days(year: i64, month: i64, day: i64) -> i64 {
    let year = if month <= 2 { year - 1 } else { year };
    let era = year.div_euclid(400);
    let of_era = year - era * 400;
    let of_year = (153 * ((month + 9) % 12) + 2) / 5 + day - 1;
    era * 146_097 + of_era * 365 + of_era / 4 - of_era / 100 + of_year - 719_468
}

/// The year, month and day of a number of days since 1970-01-01.
pub fn date(days: i64) -> (i64, i64, i64) {
    let z = days + 719_468;
    let era = z.div_euclid(146_097);
    let of_era = z - era * 146_097;
    let year = (of_era - of_era / 1460 + of_era / 36_524 - of_era / 146_096) / 365;
    let of_year = of_era - (365 * year + year / 4 - year / 100);
    let shifted = (5 * of_year + 2) / 153;
    let month = if shifted < 10 {
        shifted + 3
    } else {
        shifted - 9
    };
    let day = of_year - (153 * shifted + 2) / 5 + 1;
    (year + era * 400 + i64::from(month <= 2), month, day)
}

/// A time some calendar years later. February 29 of a year without it is March 1.
pub fn years_later(nanos: i128, years: i64) -> i128 {
    const DAY: i128 = 86_400 * SECOND;
    let (year, month, day) = date(nanos.div_euclid(DAY) as i64);
    i128::from(days(year + years, month, day)) * DAY + nanos.rem_euclid(DAY)
}

/// The nanoseconds since 1970 of a text in RFC 3339, read like Go's
/// time.Parse(time.RFC3339Nano): the hour may have one digit, the fraction may
/// follow a comma and have more than nine digits.
pub fn parse(text: &str) -> Option<i128> {
    let mut rest = text.as_bytes();
    fn digits(rest: &mut &[u8], count: usize) -> Option<i64> {
        let (head, tail) = rest.split_at_checked(count)?;
        *rest = tail;
        head.iter().try_fold(0, |n, b| {
            b.is_ascii_digit().then(|| n * 10 + i64::from(b - b'0'))
        })
    }
    fn sign(rest: &mut &[u8], wanted: u8) -> Option<()> {
        let (first, tail) = rest.split_first()?;
        *rest = tail;
        (*first == wanted).then_some(())
    }
    let year = digits(&mut rest, 4)?;
    sign(&mut rest, b'-')?;
    let month = digits(&mut rest, 2)?;
    sign(&mut rest, b'-')?;
    let day = digits(&mut rest, 2)?;
    sign(&mut rest, b'T')?;
    let short = rest.get(1) == Some(&b':');
    let hour = digits(&mut rest, if short { 1 } else { 2 })?;
    sign(&mut rest, b':')?;
    let minute = digits(&mut rest, 2)?;
    sign(&mut rest, b':')?;
    let second = digits(&mut rest, 2)?;
    let leap = year % 4 == 0 && (year % 100 != 0 || year % 400 == 0);
    let most = match month {
        2 => 28 + i64::from(leap),
        4 | 6 | 9 | 11 => 30,
        _ => 31,
    };
    if !(1..=12).contains(&month)
        || !(1..=most).contains(&day)
        || hour > 23
        || minute > 59
        || second > 59
    {
        return None;
    }
    let mut nanos = 0;
    if matches!(rest.first(), Some(b'.' | b',')) {
        let count = rest[1..].iter().take_while(|b| b.is_ascii_digit()).count();
        if count == 0 {
            return None;
        }
        for place in 0..9 {
            nanos = nanos * 10
                + i128::from(if place < count {
                    rest[1 + place] - b'0'
                } else {
                    0
                });
        }
        rest = &rest[1 + count..];
    }
    let offset = match rest {
        b"Z" => 0,
        [way @ (b'+' | b'-'), tail @ ..] => {
            rest = tail;
            let hours = digits(&mut rest, 2)?;
            sign(&mut rest, b':')?;
            let minutes = digits(&mut rest, 2)?;
            if !rest.is_empty() || hours > 24 || minutes > 60 {
                return None;
            }
            (hours * 60 + minutes) * if *way == b'-' { -60 } else { 60 }
        }
        _ => return None,
    };
    let seconds = days(year, month, day) * 86_400 + hour * 3600 + minute * 60 + second - offset;
    Some(i128::from(seconds) * SECOND + nanos)
}

/// Whether a time is in the years 1 to 9999.
pub fn in_years(nanos: i128) -> bool {
    (-62_135_596_800 * SECOND..253_402_300_800 * SECOND).contains(&nanos)
}

/// The text before the fraction, and the nanoseconds of it.
fn whole(nanos: i128) -> (String, i128) {
    let seconds = nanos.div_euclid(SECOND) as i64;
    let (year, month, day) = date(seconds.div_euclid(86_400));
    let time = seconds.rem_euclid(86_400);
    let text = format!(
        "{year:04}-{month:02}-{day:02}T{:02}:{:02}:{:02}",
        time / 3600,
        time / 60 % 60,
        time % 60
    );
    (text, nanos.rem_euclid(SECOND))
}

/// As protobuf JSON writes a time, in microseconds: 0, 3 or 6 decimals.
pub fn stamp(nanos: i128) -> String {
    let (text, part) = whole(nanos);
    match part / 1000 {
        0 => format!("{text}Z"),
        micros if micros % 1000 == 0 => format!("{text}.{:03}Z", micros / 1000),
        micros => format!("{text}.{micros:06}Z"),
    }
}

/// The milliseconds since 1970 in which a time is.
pub fn millis(nanos: i128) -> i64 {
    nanos.div_euclid(1_000_000) as i64
}

/// stamp for a time in milliseconds.
pub fn stamp_ms(millis: i64) -> String {
    stamp(i128::from(millis) * 1_000_000)
}

/// All nine decimals, which sort like the times.
pub fn sortable(nanos: i128) -> String {
    let (text, part) = whole(nanos);
    format!("{text}.{part:09}Z")
}

/// Whole seconds, as Go's time.RFC3339 writes them.
pub fn seconds(nanos: i128) -> String {
    format!("{}Z", whole(nanos).0)
}

/// As Go's time.RFC3339Nano writes a time: without zeros at the end.
pub fn shortest(nanos: i128) -> String {
    let (text, part) = whole(nanos);
    if part == 0 {
        return format!("{text}Z");
    }
    let digits = format!("{part:09}");
    format!("{text}.{}Z", digits.trim_end_matches('0'))
}

/// The protobuf Timestamp form: two digits for the hour, up to nine decimals
/// after a point, and an offset below 24 hours.
pub fn is_strict(text: &str) -> bool {
    let bytes = text.as_bytes();
    let shape = b"0000-00-00T00:00:00";
    let Some((head, tail)) = bytes.split_at_checked(shape.len()) else {
        return false;
    };
    let same = head.iter().zip(shape).all(|(b, s)| {
        if *s == b'0' {
            b.is_ascii_digit()
        } else {
            b == s
        }
    });
    let count = match tail.first() {
        Some(b'.') => tail[1..].iter().take_while(|b| b.is_ascii_digit()).count(),
        _ => 0,
    };
    if !same || tail.first() == Some(&b'.') && !(1..=9).contains(&count) {
        return false;
    }
    match &tail[if count > 0 { count + 1 } else { 0 }..] {
        b"Z" => true,
        [b'+' | b'-', a, b, b':', c, d] => {
            [a, b, c, d].iter().all(|n| n.is_ascii_digit())
                && (*a, *b) <= (b'2', b'3')
                && *c <= b'5'
        }
        _ => false,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reads_and_writes_like_go() {
        for (text, nanos) in [
            ("1970-01-01T00:00:00Z", 0),
            ("2000-02-29T12:00:00.5+01:30", 951_820_200_500_000_000),
            ("2026-01-02T3:04:05,1234567899Z", 1_767_323_045_123_456_789),
            ("1969-12-31T23:59:59.9Z", -100_000_000),
        ] {
            assert_eq!(parse(text), Some(nanos), "{text}");
        }
        for text in [
            "2026-02-29T00:00:00Z",
            "2026-01-01T24:00:00Z",
            "2026-01-01T00:00:60Z",
            "2026-01-01T00:00:00",
            "2026-01-01T00:00:00.Z",
            "2026-01-01 00:00:00Z",
            "2026-01-01T00:00:00+25:00",
        ] {
            assert_eq!(parse(text), None, "{text}");
        }
        assert_eq!(
            stamp(1_767_323_045_123_456_789),
            "2026-01-02T03:04:05.123456Z"
        );
        assert_eq!(stamp(1_767_323_045_120_000_999), "2026-01-02T03:04:05.120Z");
        assert_eq!(shortest(-100_000_000), "1969-12-31T23:59:59.9Z");
        assert_eq!(sortable(0), "1970-01-01T00:00:00.000000000Z");
        assert!(is_strict("2026-01-02T03:04:05.1+23:59"));
        assert!(!is_strict("2026-01-02T3:04:05Z"));
        assert!(!is_strict("2026-01-02T03:04:05+24:00"));
    }
}
