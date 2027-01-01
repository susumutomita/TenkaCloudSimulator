//! Time, waits and the log.
use super::{
    super::{
        Value,
        ground::{Ground, NODE},
        value::{R, quoted, type_error, value_error},
    },
    Defined,
    Run::{Plain, Waits, Writes},
};
use crate::moment::{self, SECOND};

/// Seconds.
pub const MAX_SLEEP: i64 = 31_536_000;

pub const ALL: &[Defined] = &[
    (
        "sys.now",
        "",
        Plain(|ground, _| Ok(seconds(ground.now.get()))),
    ),
    (
        "sys.log",
        "? data severity text json timeout",
        Writes(|_, a| logged(a)),
    ),
    (
        "sys.sleep",
        "seconds",
        Waits(|ground, a| {
            let Some(n) = a[0].double() else {
                return type_error(format!(
                    "The seconds of sys.sleep must be a number; got: {}",
                    a[0].kind()
                ));
            };
            if !(0.0..=MAX_SLEEP as f64).contains(&n) {
                return value_error(format!(
                    "The seconds of sys.sleep must be from 0 to {MAX_SLEEP}"
                ));
            }
            Ok(ground.now.get() + (n * SECOND as f64) as i128)
        }),
    ),
    (
        "sys.sleep_until",
        "time",
        Waits(|ground, a| {
            let until = parse(&a[0])?;
            if until > ground.now.get() + i128::from(MAX_SLEEP) * SECOND {
                return value_error("sys.sleep_until waits at most one year");
            }
            Ok(until)
        }),
    ),
    ("time.format", "seconds ? timezone", Plain(format)),
    (
        "time.parse",
        "value",
        Plain(|_, a| parse(&a[0]).map(seconds)),
    ),
];

/// Checks a log entry. There is no Cloud Logging that would keep it.
fn logged(a: &[Value]) -> R<Value> {
    let [data, severity, text, tree, timeout] = a else {
        return Ok(Value::Null);
    };
    if [data, text, tree].iter().filter(|v| !v.is_null()).count() != 1 {
        return type_error("sys.log needs exactly one of data, text and json");
    }
    if matches!(data, Value::Bytes(_)) {
        return type_error("The data of sys.log cannot be bytes");
    }
    if matches!(text, Value::Bytes(_)) {
        return type_error("The text of sys.log cannot be bytes");
    }
    if !matches!(tree, Value::Map(_) | Value::Null) {
        let kind = tree.kind();
        return type_error(format!("The json of sys.log must be a map; got: {kind}"));
    }
    if timeout.double().is_none() && !timeout.is_null() {
        let kind = timeout.kind();
        return type_error(format!(
            "The timeout of sys.log must be a number; got: {kind}"
        ));
    }
    let known = [
        "DEFAULT",
        "DEBUG",
        "INFO",
        "NOTICE",
        "WARNING",
        "ERROR",
        "CRITICAL",
        "ALERT",
        "EMERGENCY",
    ];
    match severity {
        Value::Null => Ok(Value::Null),
        Value::Text(name) if known.contains(&name.as_ref()) => Ok(Value::Null),
        _ => value_error("The severity of sys.log is not one of Cloud Logging"),
    }
}

fn seconds(at: i128) -> Value {
    Value::Double(at.div_euclid(1000) as f64 / 1e6)
}

fn parse(v: &Value) -> R<i128> {
    let Value::Text(text) = v else {
        let kind = v.kind();
        return type_error(format!("The time must be a string; got: {kind}"));
    };
    if text.len() > 64 {
        return value_error("The time is not one of RFC 3339");
    }
    match moment::parse(&text.to_ascii_uppercase()) {
        Some(at) => Ok(at),
        None => {
            let text = quoted(text, usize::MAX);
            value_error(format!("The time is not one of RFC 3339: {text}"))
        }
    }
}

fn format(ground: &Ground<'_>, a: &[Value]) -> R<Value> {
    let Some(n) = a[0].double() else {
        return type_error(format!(
            "The seconds of time.format must be a number; got: {}",
            a[0].kind()
        ));
    };
    let zone: &str = match &a[1] {
        Value::Text(name) => name,
        Value::Null => "",
        v => {
            return type_error(format!(
                "The timezone of time.format must be a string; got: {}",
                v.kind()
            ));
        }
    };
    const FIRST: f64 = -62_135_596_800.0;
    const LAST: f64 = 253_402_300_799.0;
    if !(FIRST..=LAST).contains(&n) {
        return value_error("The time is not in the years 1 to 9999");
    }
    let Some(found) = ground.zone(zone)? else {
        return value_error(format!(
            "The timezone is not one of the tz database: {}",
            quoted(zone, 40)
        ));
    };
    ground.charge(20 * NODE)?;
    let micros = (n * 1e6).round() as i64;
    let at = micros.div_euclid(1_000_000);
    let east = found.offset(at);
    let local = at + east;
    let (year, month, day) = moment::date(local.div_euclid(86_400));
    let second = local.rem_euclid(86_400);
    let mut text = format!(
        "{year:04}-{month:02}-{day:02}T{:02}:{:02}:{:02}.{:06}",
        second / 3600,
        second / 60 % 60,
        second % 60,
        micros.rem_euclid(1_000_000)
    );
    if east == 0 {
        text.push('Z');
    } else {
        let minutes = (east / 60).abs();
        text.push(if east / 60 < 0 { '-' } else { '+' });
        text += &format!("{:02}:{:02}", minutes / 60, minutes % 60);
    }
    Ok(Value::text(&text))
}
