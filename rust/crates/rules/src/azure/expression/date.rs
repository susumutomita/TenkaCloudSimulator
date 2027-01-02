//! Deterministic template date arithmetic. Timestamps have a fixed offset.
//! No system clock, locale, or time zone database participates.
use super::*;
use core::fmt::Write;

const DAY: i64 = 86_400;
const BILLION: i64 = 1_000_000_000;
const BAD_DATE: &str = "the value is not a supported date and time.";
const BAD_DURATION: &str = "the value is not an ISO 8601 duration.";
const BAD_EPOCH: &str = "the epoch time is outside the years 1 to 9999.";
const MONTHS: [&str; 12] = [
    "January",
    "February",
    "March",
    "April",
    "May",
    "June",
    "July",
    "August",
    "September",
    "October",
    "November",
    "December",
];
const DAYS: [&str; 7] = [
    "Sunday",
    "Monday",
    "Tuesday",
    "Wednesday",
    "Thursday",
    "Friday",
    "Saturday",
];

fn duration(input: &str) -> Result<i64, String> {
    let mut rest = input.strip_prefix('-').unwrap_or(input);
    if !(3..=64).contains(&rest.len()) || !rest.starts_with('P') {
        return Err(BAD_DURATION.into());
    }
    rest = &rest[1..];
    let mut units = "YMWD";
    let mut clock = false;
    let mut total = 0.0;
    while !rest.is_empty() {
        if !clock && let Some(tail) = rest.strip_prefix('T') {
            if tail.is_empty() {
                return Err(BAD_DURATION.into());
            }
            rest = tail;
            units = "HMS";
            clock = true;
            continue;
        }
        let end = rest
            .find(|c: char| !c.is_ascii_digit() && c != '.')
            .ok_or(BAD_DURATION)?;
        let n = rest[..end].parse::<f64>().map_err(|_| BAD_DURATION)?;
        let unit = rest.as_bytes()[end] as char;
        let at = units.find(unit).ok_or(BAD_DURATION)?;
        units = &units[at + 1..];
        rest = &rest[end + 1..];
        let seconds = match unit {
            'Y' => 365 * DAY,
            'M' if !clock => 30 * DAY,
            'W' => 7 * DAY,
            'D' => DAY,
            'H' => 3600,
            'M' => 60,
            'S' => 1,
            _ => unreachable!(),
        };
        total += n * (seconds * BILLION) as f64;
    }
    if total > i64::MAX as f64 / 2.0 {
        return Err("the duration is too long.".into());
    }
    Ok(if input.starts_with('-') {
        -total
    } else {
        total
    } as i64)
}

// Proleptic Gregorian day count relative to 1970-01-01. Euclidean division
// also covers year zero and dates just before it reached by subtraction.
fn january(year: i64) -> i64 {
    let y = year - 1;
    365 * y + y.div_euclid(4) - y.div_euclid(100) + y.div_euclid(400) - 719162
}
fn months(year: i64) -> [i64; 12] {
    let feb = if january(year + 1) - january(year) == 366 {
        29
    } else {
        28
    };
    [31, feb, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31]
}

#[derive(Clone, Copy)]
struct Timestamp {
    unix: i64,
    nanos: u32,
    offset: i64,
}

fn digits(text: &str) -> Option<i64> {
    if !text.bytes().all(|c| c.is_ascii_digit()) {
        return None;
    }
    text.parse().ok()
}

fn zone(text: &str) -> Option<i64> {
    if text == "Z" {
        return Some(0);
    }
    if text.len() != 6 || &text[3..4] != ":" {
        return None;
    }
    let hour = digits(&text[1..3])?;
    let minute = digits(&text[4..])?;
    if hour > 24 || minute > 60 {
        return None;
    }
    let sign = match text.as_bytes()[0] {
        b'-' => -1,
        b'+' => 1,
        _ => return None,
    };
    Some(sign * (hour * 60 + minute))
}

fn parse(text: &str) -> Option<Timestamp> {
    if text.len() > 64 || !text.is_ascii() {
        return None;
    }
    let slash = text.as_bytes().get(2) == Some(&b'/');
    let compact = text.as_bytes().get(8) == Some(&b'T');
    let (year, month, day, tail) = if compact {
        (
            digits(&text[..4])?,
            digits(&text[4..6])?,
            digits(&text[6..8])?,
            &text[8..],
        )
    } else {
        let date = text.get(..10)?;
        if slash && &date[5..6] == "/" {
            (
                digits(&date[6..])?,
                digits(&date[..2])?,
                digits(&date[3..5])?,
                &text[10..],
            )
        } else if &date[4..5] == "-" && &date[7..8] == "-" {
            (
                digits(&date[..4])?,
                digits(&date[5..7])?,
                digits(&date[8..])?,
                &text[10..],
            )
        } else {
            return None;
        }
    };
    let lengths = months(year);
    if !(1..=12).contains(&month) || !(1..=lengths[month as usize - 1]).contains(&day) {
        return None;
    }
    let days = january(year) + lengths[..month as usize - 1].iter().sum::<i64>() + day - 1;
    let mut stamp = Timestamp {
        unix: days * DAY,
        nanos: 0,
        offset: 0,
    };
    if tail.is_empty() {
        return Some(stamp);
    }
    let short = tail.starts_with('T') && !compact;
    let mut rest = if tail.starts_with('T') && !slash {
        &tail[1..]
    } else if !compact && tail.starts_with(' ') {
        tail.trim_start_matches(' ')
    } else {
        return None;
    };
    if let Some(at) = rest.find(['Z', '+', '-']) {
        if slash {
            return None;
        }
        stamp.offset = zone(&rest[at..])?;
        rest = &rest[..at];
    }
    if let Some((main, fraction)) = rest.split_once(['.', ',']) {
        if fraction.is_empty() || !fraction.bytes().all(|c| c.is_ascii_digit()) {
            return None;
        }
        let size = fraction.len().min(9);
        stamp.nanos = digits(&fraction[..size])? as u32 * 10u32.pow(9 - size as u32);
        rest = main;
    }
    let (hour, minute, second) = if compact {
        if rest.len() != 6 {
            return None;
        }
        (
            digits(&rest[..2])?,
            digits(&rest[2..4])?,
            digits(&rest[4..])?,
        )
    } else {
        let mut parts = rest.split(':');
        let h = parts.next()?;
        let m = parts.next()?;
        if !(1..=2).contains(&h.len()) || m.len() != 2 {
            return None;
        }
        let sec = match parts.next() {
            Some(s) if s.len() == 2 => digits(s)?,
            None if short && !tail.contains(['.', ',']) => 0,
            _ => return None,
        };
        if parts.next().is_some() {
            return None;
        }
        (digits(h)?, digits(m)?, sec)
    };
    if hour > 23 || minute > 59 || second > 59 {
        return None;
    }
    stamp.unix += hour * 3600 + minute * 60 + second - stamp.offset * 60;
    Some(stamp)
}

struct Calendar {
    year: i64,
    month: usize,
    day: i64,
    weekday: usize,
    hour: i64,
    minute: i64,
    second: i64,
}
impl Timestamp {
    fn epoch(unix: i64) -> Result<Self, String> {
        if !(-62135596800..=253402300799).contains(&unix) {
            return Err(BAD_EPOCH.into());
        }
        Ok(Self {
            unix,
            nanos: 0,
            offset: 0,
        })
    }
    fn add(mut self, ns: i64) -> Self {
        let subsecond = self.nanos as i64 + ns;
        self.unix += subsecond.div_euclid(BILLION);
        self.nanos = subsecond.rem_euclid(BILLION) as u32;
        self
    }
    fn calendar(self) -> Calendar {
        let local = self.unix + self.offset * 60;
        let days = local.div_euclid(DAY);
        let seconds = local.rem_euclid(DAY);
        // Inputs are four-digit years and a duration spans at most 147 years.
        let (mut year, mut end) = (-200i64, 10200i64);
        while year + 1 < end {
            let mid = (year + end).div_euclid(2);
            if january(mid) <= days {
                year = mid
            } else {
                end = mid
            }
        }
        let mut day = days - january(year) + 1;
        let lengths = months(year);
        let mut month = 0;
        while day > lengths[month] {
            day -= lengths[month];
            month += 1;
        }
        Calendar {
            year,
            month,
            day,
            weekday: (days + 4).rem_euclid(7) as usize,
            hour: seconds / 3600,
            minute: seconds / 60 % 60,
            second: seconds % 60,
        }
    }
    fn suffix(self, z: bool, minutes: bool) -> String {
        if z && self.offset == 0 {
            return "Z".into();
        }
        let n = self.offset.abs();
        let sign = if self.offset < 0 { '-' } else { '+' };
        let mut s = format!("{sign}{:02}", n / 60);
        if minutes {
            write!(s, ":{:02}", n % 60).unwrap();
        }
        s
    }
    fn rfc3339(self) -> String {
        let c = self.calendar();
        let mut s = format!(
            "{}{:04}-{:02}-{:02}T{:02}:{:02}:{:02}",
            if c.year < 0 { "-" } else { "" },
            c.year.abs(),
            c.month + 1,
            c.day,
            c.hour,
            c.minute,
            c.second
        );
        if self.nanos != 0 {
            s.push_str(format!(".{:09}", self.nanos).trim_end_matches('0'));
        }
        s.push_str(&self.suffix(true, true));
        s
    }
}

fn pattern(spec: &str) -> Result<&str, String> {
    if spec.len() > 128 {
        return Err("the date format is longer than 128 characters.".into());
    }
    if spec.len() == 2 && spec.starts_with('%') {
        return Ok(&spec[1..]);
    }
    if spec.len() != 1 {
        return Ok(spec);
    }
    Ok(match spec {
        "d" => "MM/dd/yyyy",
        "D" => "dddd, dd MMMM yyyy",
        "t" => "HH:mm",
        "T" => "HH:mm:ss",
        "f" => "dddd, dd MMMM yyyy HH:mm",
        "F" => "dddd, dd MMMM yyyy HH:mm:ss",
        "g" => "MM/dd/yyyy HH:mm",
        "G" => "MM/dd/yyyy HH:mm:ss",
        "m" | "M" => "MMMM dd",
        "Y" | "y" => "yyyy MMMM",
        "o" | "O" => "yyyy-MM-ddTHH:mm:ss.fffffffK",
        "r" | "R" => "ddd, dd MMM yyyy HH:mm:ss 'GMT'",
        "s" => "yyyy-MM-ddTHH:mm:ss",
        "u" => "yyyy-MM-dd HH:mm:ssZ",
        _ => return Err("the date format is not supported.".into()),
    })
}
fn named(n: i64, name: &str, width: usize) -> String {
    match width {
        1 | 2 => format!("{n:0width$}"),
        3 => name[..3].into(),
        _ => name.into(),
    }
}
impl Timestamp {
    fn format(mut self, spec: &str) -> Result<String, String> {
        if matches!(spec, "u" | "r" | "R") {
            self.offset = 0
        }
        let c = self.calendar();
        let mut rest = pattern(spec)?;
        let mut out = String::new();
        while let Some(ch) = rest.chars().next() {
            if matches!(ch, '\'' | '"') {
                let (literal, tail) = rest[1..]
                    .split_once(ch)
                    .ok_or("the date format has an unterminated quote.")?;
                out.push_str(literal);
                rest = tail;
                continue;
            }
            if ch == '\\' {
                rest = &rest[1..];
                if let Some(literal) = rest.chars().next() {
                    out.push(literal);
                    rest = &rest[literal.len_utf8()..];
                }
                continue;
            }
            let run = rest.chars().take_while(|&v| v == ch).count();
            let (part, tail) = rest.split_at(run * ch.len_utf8());
            rest = tail;
            let width = run.min(2);
            match ch {
                'y' => {
                    let year = if run <= 2 { c.year % 100 } else { c.year };
                    let text = year.to_string();
                    out.extend(core::iter::repeat_n('0', run.saturating_sub(text.len())));
                    out.push_str(&text);
                }
                'M' => out.push_str(&named(c.month as i64 + 1, MONTHS[c.month], run)),
                'd' => out.push_str(&named(c.day, DAYS[c.weekday], run)),
                'H' => write!(out, "{:0width$}", c.hour).unwrap(),
                'h' => write!(out, "{:0width$}", (c.hour + 11) % 12 + 1).unwrap(),
                'm' => write!(out, "{:0width$}", c.minute).unwrap(),
                's' => write!(out, "{:0width$}", c.second).unwrap(),
                'f' | 'F' => {
                    if run > 7 {
                        return Err("the date format has more than seven fraction digits.".into());
                    }
                    let digits = format!("{:07}", self.nanos / 100);
                    let fraction = &digits[..run];
                    out.push_str(if ch == 'F' {
                        fraction.trim_end_matches('0')
                    } else {
                        fraction
                    });
                }
                't' => out.push_str(&(if c.hour < 12 { "AM" } else { "PM" })[..width]),
                'K' => out.push_str(&self.suffix(true, true).repeat(run)),
                'z' => out.push_str(&self.suffix(false, run >= 3)),
                _ => out.push_str(part),
            }
        }
        Ok(out)
    }
}

/// Supplied by the caller for a single evaluation context; no live clock.
#[derive(Clone, Copy)]
pub enum DeploymentTime {
    OutsideDefault,
    ParameterDefault { unix_seconds: i64, nanos: u32 },
}

impl DeploymentTime {
    /// The function `utcNow`.
    pub fn utc_now(self, args: &[Data]) -> Result<Data, String> {
        let Self::ParameterDefault {
            unix_seconds,
            nanos,
        } = self
        else {
            return Err("The template function 'utcNow' is only allowed in the default value of a parameter.".into());
        };
        let mut base = Timestamp::epoch(unix_seconds)?;
        if nanos >= 1_000_000_000 {
            return Err(BAD_DATE.into());
        }
        base.nanos = nanos;
        let spec = match args.first() {
            None => "yyyyMMddTHHmmssZ",
            Some(Text(s)) => s.as_ref(),
            Some(_) => "",
        };
        Ok(Text(base.format(spec)?.into()))
    }
}

impl Budget<'_> {
    pub(super) fn date(&mut self, name: &str, args: &[Data]) -> Result<Data, String> {
        let output = match name {
            "datetimefromepoch" => Timestamp::epoch(args[0].integer_arg()?)?.rfc3339(),
            "datetimetoepoch" => {
                let text = args[0].text_arg()?;
                self.grow(text.len())?;
                return Ok(Integer(parse(text).ok_or(BAD_DATE)?.unix));
            }
            "datetimeadd" => {
                let input = args[0].text_arg()?;
                let delta = args[1].text_arg()?;
                let spec = args.get(2).map(Data::text_arg).transpose()?;
                let base = parse(input).ok_or(BAD_DATE)?.add(duration(delta)?);
                match spec {
                    Some(s) => base.format(s)?,
                    None => base.rfc3339(),
                }
            }
            "utcnow" => {
                return self
                    .deployment_time
                    .unwrap_or(DeploymentTime::OutsideDefault)
                    .utc_now(args);
            }
            _ => unreachable!(),
        };
        Ok(Text(output.into()))
    }
}

#[cfg(test)]
mod tests {
    use super::super::super::parse as expression;
    use super::*;

    fn run(b: &mut Budget<'_>, s: &str) -> Result<Data, String> {
        b.eval(
            &expression(s, Dialect::Template).unwrap(),
            Dialect::Template,
        )
    }

    #[test]
    fn fixed_units_epochs_and_invariant_dates() {
        let mut check = || Ok(());
        let mut b = Budget::new(500, 1024, &mut check);
        for (s, expected) in [
            ("dateTimeFromEpoch(-62135596800)", "0001-01-01T00:00:00Z"),
            ("dateTimeFromEpoch(253402300799)", "9999-12-31T23:59:59Z"),
            (
                "dateTimeAdd('2020-01-01 00:00:00Z','P1Y')",
                "2020-12-31T00:00:00Z",
            ),
            ("dateTimeAdd('02/01/2020','P1M','d')", "03/02/2020"),
            (
                "dateTimeAdd('20000301T000000Z','-PT0.000000001S')",
                "2000-02-29T23:59:59.999999999Z",
            ),
            (
                "dateTimeAdd('2026-03-04T05:06:07.120+09:00','PT0S','o')",
                "2026-03-04T05:06:07.1200000+09:00",
            ),
            (
                "dateTimeAdd('2026-03-04T05:06:07+09:00','PT0S','R')",
                "Tue, 03 Mar 2026 20:06:07 GMT",
            ),
            (
                "dateTimeAdd('2026-03-04T05:06:07.12+09:00','P0D','ddd MMMM hh:mm:ss.FFF tt zzz')",
                "Wed March 05:06:07.12 AM +09:00",
            ),
        ] {
            assert_eq!(run(&mut b, s), Ok(Text(expected.into())), "{s}");
        }
        assert_eq!(
            run(&mut b, "dateTimeToEpoch('1969-12-31T23:59:59.99Z')"),
            Ok(Integer(-1))
        );
        for bad in [
            "dateTimeFromEpoch(253402300800)",
            "dateTimeToEpoch('1900-02-29')",
            "dateTimeAdd('2025-01-01','PT1M1H')",
            "dateTimeAdd('2025-01-01','P999999Y')",
            "dateTimeAdd('2025-01-01','P0D','ffffffff')",
        ] {
            assert!(run(&mut b, bad).is_err(), "{bad}");
            assert!(b.spent().is_none());
        }
        assert!(pattern(&"y".repeat(128)).is_ok());
        assert!(pattern(&"y".repeat(129)).is_err());
    }

    #[test]
    fn deployment_time_is_explicit_and_only_visible_in_defaults() {
        let mut check = || Ok(());
        let mut b = Budget::new(100, 100, &mut check);
        assert!(run(&mut b, "utcNow()").is_err());
        let mut b = b.with_deployment_time(DeploymentTime::OutsideDefault);
        assert_eq!(
            run(&mut b, "utcNow()").unwrap_err(),
            "The template function 'utcNow' is only allowed in the default value of a parameter."
        );
        let mut b = b.with_deployment_time(DeploymentTime::ParameterDefault {
            unix_seconds: 1772568367,
            nanos: 120000000,
        });
        assert_eq!(run(&mut b, "utcNow()"), Ok(Text("20260303T200607Z".into())));
        assert_eq!(
            run(&mut b, "utcNow('o')"),
            Ok(Text("2026-03-03T20:06:07.1200000Z".into()))
        );
        let d = Dialect::Workflow;
        assert!(b.eval(&expression("utcNow()", d).unwrap(), d).is_err());
    }
}
