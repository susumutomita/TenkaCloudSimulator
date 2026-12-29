//! Provider-owned alarm documents use Go field order, decimal formatting
//! and HTML-safe strings. The historical reason may precede a config update.
use super::*;
use serde::{Deserialize, Serialize};
use serde_json::{Value, value::RawValue};
use std::io;

pub(crate) fn float(value: f64) -> String {
    if value != 0. && !(1e-4..1e6).contains(&value.abs()) {
        let scientific = format!("{value:e}");
        if let Some((m, e)) = scientific.split_once('e')
            && let Ok(n) = e.parse::<i32>()
        {
            return format!("{m}e{n:+03}");
        }
    }
    value.to_string()
}

struct Numbers;
impl serde_json::ser::Formatter for Numbers {
    fn write_f64<W: io::Write + ?Sized>(&mut self, out: &mut W, v: f64) -> io::Result<()> {
        if v != 0. && !(1e-6..1e21).contains(&v.abs()) {
            let text = format!("{v:e}");
            if let Some((m, e)) = text.split_once('e')
                && !e.starts_with('-')
            {
                return write!(out, "{m}e+{e}");
            }
            out.write_all(text.as_bytes())
        } else {
            write!(out, "{v}")
        }
    }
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
