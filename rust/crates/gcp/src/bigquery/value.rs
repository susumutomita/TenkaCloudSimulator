//! The values of columns and queries, and their texts in the state, in an
//! answer and in a statement.
use crate::moment;
use crate::text::same_name;
use regex::Regex;
use std::{cmp::Ordering, rc::Rc, sync::LazyLock};

/// A data type. Null is the type of the literal NULL.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, PartialOrd, Ord)]
pub enum Kind {
    #[default]
    Null,
    Int,
    Float,
    Bool,
    Text,
    Date,
    Timestamp,
}

impl Kind {
    /// The name in GoogleSQL.
    pub fn sql(self) -> &'static str {
        [
            "NULL",
            "INT64",
            "FLOAT64",
            "BOOL",
            "STRING",
            "DATE",
            "TIMESTAMP",
        ][self as usize]
    }
    /// The name that the API returns in a schema.
    pub fn api(self) -> &'static str {
        [
            "INTEGER",
            "INTEGER",
            "FLOAT",
            "BOOLEAN",
            "STRING",
            "DATE",
            "TIMESTAMP",
        ][self as usize]
    }
    /// The type of a schema field, which the API accepts by both names.
    pub fn named(name: &str) -> Option<Self> {
        [
            Self::Int,
            Self::Float,
            Self::Bool,
            Self::Text,
            Self::Date,
            Self::Timestamp,
        ]
        .into_iter()
        .find(|kind| same_name(name, kind.sql()) || same_name(name, kind.api()))
    }
}

/// One cell. Dates are days and timestamps microseconds since 1970.
#[derive(Clone, Debug, Default)]
pub enum Cell {
    #[default]
    Null,
    Int(i64),
    Float(f64),
    Bool(bool),
    Text(Rc<str>),
    Date(i64),
    Timestamp(i64),
}

/// Equal spelling, so that 0.0 and -0.0 are two literals.
impl PartialEq for Cell {
    fn eq(&self, other: &Self) -> bool {
        match (self, other) {
            (Self::Null, Self::Null) => true,
            (Self::Float(a), Self::Float(b)) => a.to_bits() == b.to_bits(),
            (Self::Bool(a), Self::Bool(b)) => a == b,
            (Self::Text(a), Self::Text(b)) => a == b,
            (Self::Int(a), Self::Int(b))
            | (Self::Date(a), Self::Date(b))
            | (Self::Timestamp(a), Self::Timestamp(b)) => a == b,
            _ => false,
        }
    }
}

/// NaN is the lowest number.
fn floats(a: f64, b: f64) -> Ordering {
    a.partial_cmp(&b)
        .unwrap_or_else(|| b.is_nan().cmp(&a.is_nan()))
}

impl Cell {
    pub fn kind(&self) -> Kind {
        match self {
            Self::Null => Kind::Null,
            Self::Int(_) => Kind::Int,
            Self::Float(_) => Kind::Float,
            Self::Bool(_) => Kind::Bool,
            Self::Text(_) => Kind::Text,
            Self::Date(_) => Kind::Date,
            Self::Timestamp(_) => Kind::Timestamp,
        }
    }
    pub fn is_null(&self) -> bool {
        matches!(self, Self::Null)
    }
    pub fn is_true(&self) -> bool {
        matches!(self, Self::Bool(true))
    }
    pub fn is_nan(&self) -> bool {
        matches!(self, Self::Float(f) if f.is_nan())
    }
    /// The bytes of a text.
    pub fn bytes(&self) -> usize {
        match self {
            Self::Text(text) => text.len(),
            _ => 0,
        }
    }
    /// The documented logical size.
    pub fn size(&self) -> i64 {
        match self {
            Self::Null => 0,
            Self::Bool(_) => 1,
            Self::Text(text) => 2 + text.len() as i64,
            _ => 8,
        }
    }
    /// The order of two values of one type that are not NULL.
    pub fn order(&self, other: &Self) -> Ordering {
        match (self, other) {
            (Self::Text(a), Self::Text(b)) => a.cmp(b),
            (Self::Float(a), Self::Float(b)) => floats(*a, *b),
            (Self::Bool(a), Self::Bool(b)) => a.cmp(b),
            (Self::Int(a), Self::Int(b))
            | (Self::Date(a), Self::Date(b))
            | (Self::Timestamp(a), Self::Timestamp(b)) => a.cmp(b),
            _ => Ordering::Equal,
        }
    }

    /// The text in the state, which stored reads back.
    pub fn text(&self) -> String {
        match self {
            Self::Null => String::new(),
            Self::Int(n) | Self::Timestamp(n) => n.to_string(),
            Self::Float(f) => general(*f),
            Self::Bool(b) => b.to_string(),
            Self::Text(text) => text.to_string(),
            Self::Date(day) => {
                let (year, month, day) = moment::date(*day);
                format!("{year:04}-{month:02}-{day:02}")
            }
        }
    }
    pub fn stored(kind: Kind, text: &str) -> Result<Self, String> {
        let broken = || "a stored BigQuery cell is not of its type".to_owned();
        Ok(match kind {
            Kind::Float => Self::Float(text.parse().map_err(|_| broken())?),
            Kind::Bool => Self::Bool(text == "true"),
            Kind::Text => Self::Text(text.into()),
            Kind::Date => Self::Date(day(text).ok_or_else(broken)?),
            Kind::Timestamp => Self::Timestamp(text.parse().map_err(|_| broken())?),
            Kind::Null | Kind::Int => Self::Int(text.parse().map_err(|_| broken())?),
        })
    }

    /// The value in an answer. The default form of a TIMESTAMP is a number of
    /// seconds in a float, as in BigQuery.
    pub fn wire(&self, int64_timestamp: bool) -> Option<String> {
        match self {
            Self::Null => None,
            Self::Float(f) => Some(float(*f)),
            Self::Timestamp(n) if !int64_timestamp => Some(float(*n as f64 / 1e6)),
            other => Some(other.text()),
        }
    }
}

/// The shortest digits of a number, with an exponent when it is large or small.
fn general(f: f64) -> String {
    if f.is_nan() {
        return "NaN".into();
    }
    if f.is_infinite() {
        return if f > 0.0 { "+Inf" } else { "-Inf" }.into();
    }
    let text = format!("{f:e}");
    let (digits, exponent) = text.split_once('e').unwrap_or((&text, "0"));
    let exponent: i32 = exponent.parse().unwrap_or_default();
    if (-4..6).contains(&exponent) {
        return f.to_string();
    }
    let sign = if exponent < 0 { '-' } else { '+' };
    format!("{digits}e{sign}{:02}", exponent.abs())
}

/// A FLOAT64 as BigQuery writes it.
pub fn float(f: f64) -> String {
    if f.is_nan() {
        return "NaN".into();
    }
    if f.is_infinite() {
        return if f > 0.0 { "Infinity" } else { "-Infinity" }.into();
    }
    let size = f.abs();
    let (mut digits, power) = if size != 0.0 && !(1e-3..1e7).contains(&size) {
        let text = format!("{f:E}");
        let (digits, power) = text.split_once('E').unwrap_or((&text, "0"));
        (digits.to_owned(), format!("E{power}"))
    } else {
        (f.to_string(), String::new())
    };
    if !digits.contains('.') {
        digits.push_str(".0");
    }
    digits + &power
}

fn pattern(text: &str) -> Regex {
    Regex::new(text).expect("fixed pattern")
}

/// A date from 0001-01-01 to 9999-12-31 as days since 1970.
pub fn day(text: &str) -> Option<i64> {
    static DATE: LazyLock<Regex> =
        LazyLock::new(|| pattern("^([0-9]{4})-([0-9]{1,2})-([0-9]{1,2})$"));
    let parts = DATE.captures(text)?;
    let full = format!(
        "{}-{:0>2}-{:0>2}T00:00:00Z",
        &parts[1], &parts[2], &parts[3]
    );
    let nanos = moment::parse(&full).filter(|_| &parts[1] != "0000")?;
    i64::try_from(nanos.div_euclid(86_400 * moment::SECOND)).ok()
}

const DAY: i64 = 86_400 * 1_000_000;

/// A timestamp as microseconds since 1970. The time zone is UTC, Z or an
/// offset, and UTC when there is none.
pub fn instant(text: &str) -> Option<i64> {
    static TIMESTAMP: LazyLock<Regex> = LazyLock::new(|| {
        pattern(
            "^([0-9]{4}-[0-9]{1,2}-[0-9]{1,2})(?:[ Tt]([0-9]{1,2}):([0-9]{1,2}):([0-9]{1,2})(?:\\.([0-9]{1,6}))?)?(?: ?(?:[Zz]|UTC)| ?([+-])([0-9]{1,2})(?::([0-9]{1,2}))?)?$",
        )
    });
    let parts = TIMESTAMP.captures(text)?;
    let part = |i| parts.get(i).map_or("", |m| m.as_str());
    let number = |i, below| {
        let n: i64 = format!("0{}", part(i)).parse().ok()?;
        (n < below).then_some(n)
    };
    let seconds =
        day(part(1))? * 86_400 + number(2, 24)? * 3600 + number(3, 60)? * 60 + number(4, 60)?;
    let offset = number(7, 15)? * 3600 + number(8, 60)? * 60;
    let offset = if part(6) == "+" { -offset } else { offset };
    let fraction: i64 = format!("{:0<6}", part(5)).parse().ok()?;
    let micros = (seconds + offset) * 1_000_000 + fraction;
    let days = day("0001-01-01")?..day("9999-12-31")? + 1;
    days.contains(&micros.div_euclid(DAY)).then_some(micros)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn numbers_have_the_texts_of_bigquery_and_of_the_state() {
        for (number, wire, text) in [
            (0.0, "0.0", "0"),
            (-0.0, "-0.0", "-0"),
            (12.5, "12.5", "12.5"),
            (1e7, "1.0E7", "1e+07"),
            (123_456.0, "123456.0", "123456"),
            (1_234_567.0, "1234567.0", "1.234567e+06"),
            (0.0001, "1.0E-4", "0.0001"),
            (0.00001, "1.0E-5", "1e-05"),
            (1.704_067_2e9, "1.7040672E9", "1.7040672e+09"),
            (f64::NEG_INFINITY, "-Infinity", "-Inf"),
            (f64::NAN, "NaN", "NaN"),
        ] {
            assert_eq!(float(number), wire);
            let cell = Cell::Float(number);
            assert_eq!(cell.text(), text);
            assert_eq!(
                Cell::stored(Kind::Float, text).unwrap().order(&cell),
                Ordering::Equal
            );
        }
    }

    #[test]
    fn dates_and_timestamps_are_in_their_range() {
        assert_eq!(day("1970-1-2"), Some(1));
        assert_eq!(Cell::Date(-1).text(), "1969-12-31");
        for text in ["2026-02-29", "0000-01-01", "26-01-01", "2026-01-01 "] {
            assert_eq!(day(text), None, "{text}");
        }
        assert_eq!(instant("1970-01-01 01:00:00.5+1"), Some(500_000));
        assert_eq!(instant("1970-01-01"), Some(0));
        assert_eq!(instant("1970-01-01T00:00:01 UTC"), Some(1_000_000));
        for text in [
            "1970-01-01 24:00:00",
            "1970-01-01 00:00:00+15",
            "0001-01-01 00:00:00+1",
            "9999-12-31 23:59:59-1",
            "1970-01-01 00:00",
        ] {
            assert_eq!(instant(text), None, "{text}");
        }
    }
}
