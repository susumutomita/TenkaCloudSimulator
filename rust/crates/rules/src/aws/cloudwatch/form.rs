//! Validation of decoded, duplicate-free CloudWatch Query fields.
use super::{AlarmDimension, Query, Sample};
use alloc::{collections::BTreeMap, format, string::String, vec::Vec};

#[derive(Debug, PartialEq, Eq)]
pub struct Error(pub &'static str, pub String);

pub(super) type Result<T> = core::result::Result<T, Error>;

pub(super) fn invalid(message: impl Into<String>) -> Error {
    Error("InvalidParameterValue", message.into())
}

pub struct Form(pub BTreeMap<String, String>);

pub fn printable(s: &str, max: usize) -> bool {
    s.len() <= max && !s.trim().is_empty() && s.bytes().all(|b| (32..=126).contains(&b))
}

pub(super) fn metric_name(s: &str) -> bool {
    !s.trim().is_empty()
        && s.chars().count() <= 255
        && !s
            .chars()
            .any(|c| c.is_control() || matches!(c, '\u{fffe}' | '\u{ffff}'))
}

pub fn statistic(s: &str) -> bool {
    matches!(s, "SampleCount" | "Average" | "Sum" | "Minimum" | "Maximum")
}

pub(super) fn unit(s: &str) -> bool {
    matches!(
        s,
        "Seconds" | "Microseconds" | "Milliseconds" | "Percent" | "None"
    ) || matches!(
        s.strip_suffix("/Second").unwrap_or(s),
        "Bytes"
            | "Kilobytes"
            | "Megabytes"
            | "Gigabytes"
            | "Terabytes"
            | "Bits"
            | "Kilobits"
            | "Megabits"
            | "Gigabits"
            | "Terabits"
            | "Count"
    )
}

pub fn bounded(value: f64) -> bool {
    value.abs() <= f64::from_bits((1023 + 360) << 52)
}

// Rust's finite decimal grammar allows the same optional sign, point and
// exponent. The magnitude check also excludes NaN and either infinity.
pub(super) fn decimal(s: &str) -> Option<f64> {
    s.parse().ok().filter(|n| bounded(*n))
}

const SECOND: i128 = 1_000_000_000;
const MINUTE: i128 = 60 * SECOND;

/// Unix nanoseconds over the entire four-digit year range. The Go RFC3339Nano
/// parser permits a single-digit hour, a comma, and excess fractional digits.
pub fn timestamp(s: &str) -> Option<i128> {
    if !s.is_ascii() {
        return None;
    }
    fn digits(s: &str, width: usize) -> Option<i128> {
        (s.len() == width && s.bytes().all(|b| b.is_ascii_digit())).then(|| s.parse().ok())?
    }
    let (date, time) = s.split_once('T')?;
    let mut parts = date.split('-');
    let year = digits(parts.next()?, 4)?;
    let month = digits(parts.next()?, 2)?;
    let day = digits(parts.next()?, 2)?;
    if parts.next().is_some() || !(1..=12).contains(&month) {
        return None;
    }
    let leap = year % 4 == 0 && (year % 100 != 0 || year % 400 == 0);
    let months = [
        31,
        if leap { 29 } else { 28 },
        31,
        30,
        31,
        30,
        31,
        31,
        30,
        31,
        30,
        31,
    ];
    let m = month as usize - 1;
    if day == 0 || day > months[m] {
        return None;
    }
    let through = |y: i128| 365 * y + y.div_euclid(4) - y.div_euclid(100) + y.div_euclid(400);
    let days = through(year - 1) - through(1969) + months[..m].iter().sum::<i128>() + day - 1;
    let (clock, offset) = if let Some(clock) = time.strip_suffix('Z') {
        (clock, 0)
    } else {
        let (clock, zone) = time.split_at_checked(time.len().checked_sub(6)?)?;
        let sign = match zone.as_bytes()[0] {
            b'+' => 1,
            b'-' => -1,
            _ => return None,
        };
        let (h, m) = zone[1..].split_once(':')?;
        let (h, m) = (digits(h, 2)?, digits(m, 2)?);
        if h > 24 || m > 60 {
            return None;
        }
        (clock, sign * (h * 60 + m))
    };
    let (h, rest) = clock.split_once(':')?;
    let (m, sec) = rest.split_once(':')?;
    if !(1..=2).contains(&h.len()) {
        return None;
    }
    let (sec, nanos) = if let Some((sec, frac)) = sec.split_once(['.', ',']) {
        if frac.is_empty() || !frac.bytes().all(|b| b.is_ascii_digit()) {
            return None;
        }
        let n = frac.len().min(9);
        (sec, digits(&frac[..n], n)? * 10i128.pow((9 - n) as u32))
    } else {
        (sec, 0)
    };
    let (h, m, sec) = (digits(h, h.len())?, digits(m, 2)?, digits(sec, 2)?);
    if h > 23 || m > 59 || sec > 59 {
        return None;
    }
    Some(((days * 24 + h) * 60 + m - offset) * MINUTE + sec * SECOND + nanos)
}

// The identity of a dimension set is the sorted, HTML-escaped string key
// shared by alarms and metrics. Only printable ASCII has passed validation.
fn dimension_key(dims: &BTreeMap<String, String>) -> String {
    fn quoted(out: &mut String, s: &str) {
        out.push('"');
        for c in s.chars() {
            match c {
                '"' | '\\' => {
                    out.push('\\');
                    out.push(c);
                }
                '<' => out.push_str(r"\u003c"),
                '>' => out.push_str(r"\u003e"),
                '&' => out.push_str(r"\u0026"),
                _ => out.push(c),
            }
        }
        out.push('"');
    }
    let mut key = String::from("{");
    for (i, (name, value)) in dims.iter().enumerate() {
        if i > 0 {
            key.push(',');
        }
        quoted(&mut key, name);
        key.push(':');
        quoted(&mut key, value);
    }
    key.push('}');
    key
}

impl Form {
    pub(super) fn required(&mut self, key: &str) -> Result<String> {
        self.0
            .remove(key)
            .ok_or_else(|| Error("MissingParameter", format!("Missing required {key}.")))
    }

    pub fn namespace(&mut self) -> Result<String> {
        let n = self.required("Namespace")?;
        if !printable(&n, 255) || n.starts_with(':') || n.starts_with("AWS/") {
            return Err(invalid("Use a printable custom namespace outside AWS/."));
        }
        Ok(n)
    }

    pub(super) fn dimensions(&mut self, prefix: &str) -> Result<(String, Vec<AlarmDimension>)> {
        let mut dims = BTreeMap::new();
        if let Some(literal) = self.0.remove(prefix) {
            if !literal.is_empty() {
                return Err(invalid(
                    "Dimension lists use numbered members or an empty value.",
                ));
            }
        } else {
            for i in 1.. {
                let p = format!("{prefix}.member.{i}.");
                let Some(name) = self.0.remove(&format!("{p}Name")) else {
                    break;
                };
                let value = self.0.remove(&format!("{p}Value")).unwrap_or_default();
                if i > 30
                    || !printable(&name, 255)
                    || name.starts_with(':')
                    || !printable(&value, 1024)
                {
                    return Err(invalid("Invalid metric dimension."));
                }
                if dims.insert(name, value).is_some() {
                    return Err(invalid("Dimension names must be unique."));
                }
            }
        }
        Ok((
            dimension_key(&dims),
            dims.into_iter()
                .map(|(name, value)| AlarmDimension { name, value })
                .collect(),
        ))
    }

    pub fn samples(mut self, now_ns: i64) -> Result<Vec<Sample>> {
        let mut result = Vec::new();
        let now = i128::from(now_ns);
        for i in 1.. {
            let p = format!("MetricData.member.{i}.");
            let Some(name) = self.0.remove(&format!("{p}MetricName")) else {
                break;
            };
            if i > 1000 || !metric_name(&name) {
                return Err(invalid("Invalid metric name or batch size."));
            }
            let (dimensions, _) = self.dimensions(&format!("{p}Dimensions"))?;
            let raw = self
                .0
                .remove(&format!("{p}Value"))
                .ok_or_else(|| Error("MissingParameter", "Missing required Value.".into()))?;
            let value = decimal(&raw).ok_or_else(|| {
                invalid("Value must be a finite number between -2^360 and 2^360.")
            })?;
            let u = self
                .0
                .remove(&format!("{p}Unit"))
                .unwrap_or_else(|| "None".into());
            if !unit(&u) {
                return Err(invalid("Unknown metric unit."));
            }
            if self
                .0
                .remove(&format!("{p}StorageResolution"))
                .is_some_and(|v| v != "60")
            {
                return Err(invalid("Only 60-second storage resolution is supported."));
            }
            let at = match self.0.remove(&format!("{p}Timestamp")) {
                Some(s) => timestamp(&s).ok_or_else(|| invalid("Invalid metric timestamp."))?,
                None => now,
            };
            if !(now - 14 * 24 * 60 * MINUTE..=now + 120 * MINUTE).contains(&at) {
                return Err(invalid(
                    "Timestamp must be within the last two weeks or next two hours.",
                ));
            }
            result.push(Sample {
                name,
                dimensions,
                unit: u,
                at: at as i64,
                value,
            });
        }
        if result.is_empty() {
            return Err(Error(
                "MissingParameter",
                "Missing required MetricData.".into(),
            ));
        }
        if !self.0.is_empty() {
            return Err(invalid(
                "Unsupported, incomplete or noncontiguous metric fields.",
            ));
        }
        Ok(result)
    }

    pub fn query(mut self) -> Result<Query> {
        let name = self.required("MetricName")?;
        if !metric_name(&name) {
            return Err(invalid("Invalid metric name."));
        }
        let (dimensions, _) = self.dimensions("Dimensions")?;
        let u = self.0.remove("Unit");
        if u.as_deref().is_some_and(|s| !unit(s)) {
            return Err(invalid("Unknown metric unit."));
        }
        let mut stats = alloc::collections::BTreeSet::new();
        for i in 1.. {
            let Some(stat) = self.0.remove(&format!("Statistics.member.{i}")) else {
                break;
            };
            if !statistic(&stat) || !stats.insert(stat) {
                return Err(invalid("Specify distinct basic statistics."));
            }
        }
        if stats.is_empty() {
            return Err(Error(
                "MissingParameter",
                "Missing required Statistics.".into(),
            ));
        }
        let mut time = |key| {
            timestamp(&self.required(key)?).ok_or_else(|| invalid("Invalid query timestamp."))
        };
        let start = time("StartTime")?;
        let end = time("EndTime")?;
        let period = self.required("Period")?.parse::<i32>().unwrap_or_default();
        if period < 60 || period % 60 != 0 || start >= end {
            return Err(invalid(
                "Use a positive multiple of 60 seconds and an increasing interval.",
            ));
        }
        let start = start.div_euclid(MINUTE) * MINUTE;
        if end - start > 1440 * i128::from(period) * SECOND {
            return Err(invalid("The request spans more than 1440 time buckets."));
        }
        if !self.0.is_empty() {
            return Err(invalid("Unsupported or incomplete statistics fields."));
        }
        Ok(Query {
            name,
            dimensions,
            unit: u.unwrap_or_default(),
            start,
            end,
            period: period.into(),
            stats,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample(stamp: &str) -> Form {
        Form(
            [
                ("MetricName", "温度"),
                ("Value", "+.5E1"),
                ("Timestamp", stamp),
                ("Dimensions.member.1.Name", "z"),
                ("Dimensions.member.1.Value", "<&>"),
                ("Dimensions.member.2.Name", "a"),
                ("Dimensions.member.2.Value", r#"a"b"#),
            ]
            .into_iter()
            .map(|(k, v)| (format!("MetricData.member.1.{k}"), v.into()))
            .collect(),
        )
    }

    #[test]
    fn sample_identity_and_bounds() {
        let batch = sample("1970-01-01T3:00:00+01:00").samples(0).unwrap();
        assert_eq!(
            batch[0].dimensions,
            r#"{"a":"a\"b","z":"\u003c\u0026\u003e"}"#
        );
        assert_eq!((batch[0].value, batch[0].at), (5., 7_200_000_000_000));
        assert!(
            sample("1970-01-01T02:00:00,0000000011Z")
                .samples(0)
                .is_err()
        );
        assert!(sample("1969-12-18T00:00:00Z").samples(0).is_ok());
        assert!(sample("1969-12-17T23:59:59.999999999Z").samples(0).is_err());
        let mut f = sample("1970-01-01T00:00:00Z");
        f.0.insert("MetricData.member.1.Dimensions".into(), String::new());
        assert!(f.samples(0).is_err());
        for invalid in ["1e120", "NaN", "inf", "1_000", "0x2"] {
            assert_eq!(decimal(invalid), None);
        }
    }

    #[test]
    fn query_truncates_start_before_counting_buckets() {
        let query = |end: &str| {
            Form(
                [
                    ("MetricName", "温度"),
                    ("Statistics.member.1", "Sum"),
                    ("StartTime", "1969-12-31T23:59:59.9Z"),
                    ("EndTime", end),
                    ("Period", "+60"),
                ]
                .into_iter()
                .map(|(k, v)| (k.into(), v.into()))
                .collect(),
            )
            .query()
        };
        assert_eq!(query("1970-01-01T23:59:00Z").unwrap().start, -MINUTE);
        assert_eq!(
            query("1970-01-01T23:59:00.000000001Z").unwrap_err().1,
            "The request spans more than 1440 time buckets."
        );
        assert!(timestamp("1900-02-29T00:00:00Z").is_none());
        assert_eq!(timestamp("2000-02-29T00:00:00Z"), Some(951782400 * SECOND));
        assert!(timestamp("2000-02-29T00:00:00").is_none());
    }
}
