//! Provider-owned alarm documents use Go field order, decimal formatting
//! and HTML-safe strings. The historical reason may precede a config update.
use super::*;
use serde::{Deserialize, Serialize};
use serde_json::{Value, value::RawValue};
use std::io;

// An implicit precision can round the last digit of a shortest
// representation away from zero when the exact value is halfway.
// Use the shortest length with explicit precision for ties to even.
fn number(v: f64, xml: bool) -> String {
    let shortest = format!("{v:e}");
    let Some((mantissa, exponent)) = shortest.split_once('e') else {
        return v.to_string();
    };
    let Ok(exp) = exponent.parse::<i32>() else {
        return v.to_string();
    };
    let precision = mantissa
        .split_once('.')
        .map_or(0, |(_, fraction)| fraction.len());
    let fixed = if xml { -4..6 } else { -6..21 };
    if fixed.contains(&exp) {
        if exp > precision as i32 {
            // Display retains the shortest significant digits for large integers.
            return v.to_string();
        }
        let places = (precision as i32 - exp) as usize;
        return format!("{v:.places$}");
    }
    let rounded = format!("{v:.precision$e}");
    let mantissa = rounded.split_once('e').map_or(mantissa, |(m, _)| m);
    if xml {
        format!("{mantissa}e{exp:+03}")
    } else {
        format!("{mantissa}e{exp:+}")
    }
}
pub(crate) fn float(value: f64) -> String {
    number(value, true)
}
struct Numbers;
impl serde_json::ser::Formatter for Numbers {
    fn write_f64<W: io::Write + ?Sized>(&mut self, out: &mut W, v: f64) -> io::Result<()> {
        out.write_all(number(v, false).as_bytes())
    }
}

#[cfg(test)]
#[test]
fn shortest_halfway_values_use_even_last_digit() {
    let v = 2f64.powi(50) + 0.25;
    assert_eq!(float(v), "1.1258999068426242e+15");
    assert_eq!(number(v, false), "1125899906842624.2");
    assert_eq!(float(1e-5), "1e-05");
    assert_eq!(number(1e-5, false), "0.00001");
    assert_eq!(number(1e20, false), "100000000000000000000");
    assert_eq!(
        number(1_000_000_000_000_000_200.0, false),
        "1000000000000000300"
    );
    assert_eq!(number(-0.0, false), "-0");
}
pub(super) fn encode(v: &impl Serialize) -> Result<String> {
    let mut raw = Vec::new();
    v.serialize(&mut serde_json::Serializer::with_formatter(
        &mut raw, Numbers,
    ))
    .map_err(|_| internal())?;
    Ok(String::from_utf8(raw)
        .map_err(|_| internal())?
        .replace('&', r"\u0026")
        .replace('<', r"\u003c")
        .replace('>', r"\u003e")
        .replace('\u{2028}', r"\u2028")
        .replace('\u{2029}', r"\u2029"))
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
struct Reason {
    version: String,
    start: String,
    end: String,
    statistic: String,
    sample_count: i64,
    value: Option<f64>,
    threshold: f64,
}
pub(super) fn reason(o: &AlarmObservation) -> Result<(String, String)> {
    let text = if let Some(v) = o.value {
        if !v.is_finite() {
            return Err(internal());
        }
        format!(
            "Local completed-minute evaluation: {} samples, {}={}, {} {}.",
            o.sample_count,
            o.statistic,
            float(v),
            o.comparison_operator,
            float(o.threshold)
        )
    } else {
        "Local completed-minute evaluation: no eligible observations; no statistic was measured."
            .into()
    };
    let data = Reason {
        version: "1.0".into(),
        start: timestamp(o.start.into())?,
        end: timestamp(o.end.into())?,
        statistic: o.statistic.clone(),
        sample_count: o.sample_count,
        value: o.value,
        threshold: o.threshold,
    };
    Ok((text, encode(&data)?))
}
fn valid_reason(a: &MetricAlarm) -> bool {
    let Ok(fields) = serde_json::from_str::<BTreeMap<String, &RawValue>>(&a.state_reason_data)
    else {
        return false;
    };
    let insufficient = a.state_value == "INSUFFICIENT_DATA";
    if fields.len() == 2 {
        return insufficient
            && fields.get("version").is_some_and(|s| s.get() == r#""1.0""#)
            && fields
                .get("reason")
                .is_some_and(|s| s.get() == r#""created""#);
    }
    if fields.len() != 7 || !fields.contains_key("Value") {
        return false;
    }
    let Ok(data) = serde_json::from_str::<Reason>(&a.state_reason_data) else {
        return false;
    };
    let (Some(start), Some(end)) = (form::timestamp(&data.start), form::timestamp(&data.end))
    else {
        return false;
    };
    data.version == "1.0"
        && form::statistic(&data.statistic)
        && form::bounded(data.threshold)
        && (0..=SAMPLES).contains(&data.sample_count)
        && start % i128::from(MINUTE) == 0
        && end - start == i128::from(MINUTE)
        && if data.sample_count == 0 {
            insufficient && data.value.is_none()
        } else {
            !insufficient && data.value.is_some_and(f64::is_finite)
        }
}

fn decode(raw: &str) -> Result<MetricAlarm> {
    let fields: BTreeMap<String, &RawValue> = serde_json::from_str(raw).map_err(|_| internal())?;
    let mut a: MetricAlarm = serde_json::from_str(raw).map_err(|_| internal())?;
    // Use a correctly rounded decimal parse for the comparison itself.
    a.config.threshold = fields
        .get("Threshold")
        .ok_or_else(internal)?
        .get()
        .parse()
        .map_err(|_| internal())?;
    let expected = serde_json::to_value(&a).map_err(|_| internal())?;
    let expected = expected.as_object().ok_or_else(internal)?;
    if fields.len() != expected.len()
        || !fields.iter().all(|(k, v)| {
            expected.contains_key(k)
                && (v.get() != "null" || k == "Dimensions" && expected[k] == Value::Null)
        })
        || (a.dimensions.is_empty() && fields["Dimensions"].get() != "null")
        || !alarm_form::valid_saved_alarm(&a)
        || !valid_reason(&a)
    {
        return Err(internal());
    }
    Ok(a)
}
pub(super) fn read(tx: &Transaction<'_>, region: &str, name: &str) -> Result<Option<MetricAlarm>> {
    let row: Option<(String, String)> = tx
        .query_row(
            "SELECT generation,document FROM aws_cloudwatch_alarms
        WHERE region=? AND name=?",
            [region, name],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?;
    let Some((generation, raw)) = row else {
        return Ok(None);
    };
    let a = decode(&raw)?;
    if generation.len() != 32
        || !generation.bytes().all(|b| b.is_ascii_hexdigit())
        || generation != a.generation
        || a.alarm_name != name
        || a.alarm_arn != alarm_form::alarm_arn(region, name)
    {
        return Err(internal());
    }
    Ok(Some(a))
}
