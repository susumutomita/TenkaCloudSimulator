use crate::raw::Raw;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

// Go uses the shortest round-tripping precision with ties to even.
// Explicit precision makes Rust use ties to even for the final digit.
pub(in crate::value) fn float(text: &str, protocol: &str) -> Option<Raw> {
    let n = text.parse::<f64>().ok()?;
    if !n.is_finite() {
        return None;
    }
    let shortest = format!("{n:e}");
    let (digits, exponent) = shortest.split_once('e')?;
    let exp = exponent.parse::<i32>().ok()?;
    let precision = digits.split_once('.').map_or(0, |(_, digits)| digits.len());
    let xml = matches!(protocol, "query" | "ec2" | "rest-xml");
    // XML formatting follows strconv.FormatFloat('g'), with its own
    // exponent thresholds. Preserve a floating token for the XML writer.
    let scientific = if xml {
        !(-4..6).contains(&exp)
    } else {
        n != 0.0 && !(1e-6..1e21).contains(&n.abs())
    };
    let token = if scientific {
        let rounded = format!("{n:.precision$e}");
        let (mantissa, _) = rounded.split_once('e')?;
        if xml {
            format!("{mantissa}e{exp:+03}")
        } else {
            format!("{mantissa}e{exp:+}")
        }
    } else if exp > precision as i32 {
        // Fixed notation can end in zeros that are not significant.
        // E.g. the shortest form of 1000000000000000128 ends in 100.
        let rounded = format!("{n:.precision$e}");
        let (mantissa, _) = rounded.split_once('e')?;
        mantissa.replace('.', "") + &"0".repeat(exp as usize - precision)
    } else if xml && n == 0.0 && n.is_sign_negative() {
        "-0.0".to_owned()
    } else {
        let places = (precision as i32 - exp).max(0) as usize;
        format!("{n:.places$}")
    };
    Some(Raw::Number(token))
}

pub(super) fn timestamp(text: &str, protocol: &str, format: Option<&str>) -> Option<Raw> {
    let millis = parse(text)?.div_euclid(1_000_000);
    if matches!(protocol, "query" | "ec2" | "rest-xml") || format == Some("iso8601") {
        // Four-digit local dates can cross either year boundary in UTC.
        let (date, year) = if millis >= 253402300800000 {
            (millis - 365 * 86_400_000i128, Some("10000"))
        } else {
            (millis, None)
        };
        let utc = OffsetDateTime::from_unix_timestamp_nanos(date * 1_000_000).ok()?;
        let year = year.map_or_else(
            || {
                if utc.year() < 0 {
                    "-0001".into()
                } else {
                    format!("{:04}", utc.year())
                }
            },
            str::to_owned,
        );
        return Some(Raw::String(format!(
            "{year}-{:02}-{:02}T{:02}:{:02}:{:02}.{:03}Z",
            u8::from(utc.month()),
            utc.day(),
            utc.hour(),
            utc.minute(),
            utc.second(),
            utc.millisecond()
        )));
    }
    Some(Raw::Number((millis as f64 / 1000.0).to_string()))
}

// Go's RFC3339Nano parser requires uppercase separators but also accepts
// a one-digit hour, a comma for the fraction and extra fractional digits.
fn parse(text: &str) -> Option<i128> {
    if !text.is_ascii() || text.as_bytes().get(10) != Some(&b'T') || text.ends_with('z') {
        return None;
    }
    let mut normalized = text.replace(',', ".");
    if normalized.as_bytes().get(12) == Some(&b':') {
        normalized.insert(11, '0');
    }
    if normalized.get(17..19) == Some("60") {
        return None;
    }
    // Go permits hour 24 and minute 60 in a numeric offset. Parse
    // the civil part through time, then apply the offset arithmetically.
    let offset = if normalized.ends_with('Z') {
        0
    } else {
        let end = normalized.len().checked_sub(6)?;
        let zone = &normalized[end..];
        let sign = match zone.as_bytes()[0] {
            b'+' => 1,
            b'-' => -1,
            _ => return None,
        };
        let (h, m) = zone[1..].split_once(':')?;
        if h.len() != 2 || m.len() != 2 || !h.bytes().chain(m.bytes()).all(|b| b.is_ascii_digit()) {
            return None;
        }
        let (h, m) = (h.parse::<i128>().ok()?, m.parse::<i128>().ok()?);
        if h > 24 || m > 60 {
            return None;
        }
        normalized.truncate(end);
        normalized.push('Z');
        sign * (h * 60 + m)
    };
    let instant = OffsetDateTime::parse(&normalized, &Rfc3339).ok()?;
    Some(instant.unix_timestamp_nanos() - offset * 60_000_000_000)
}
