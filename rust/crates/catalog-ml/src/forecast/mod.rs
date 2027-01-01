//! Amazon Forecast: imports of CSV objects, and predictors and forecasts of
//! the simulator's own seasonal baseline. It is none of Amazon's algorithms.
mod baseline;
mod input;
mod jobs;
pub(crate) mod serve;
mod statistics;
#[cfg(test)]
mod tests;
mod training;

use rusqlite::{OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::store;
use time::{Date, Month, OffsetDateTime, PrimitiveDateTime, macros::format_description};

/// What a request of Forecast meets.
#[derive(Debug, PartialEq)]
pub(crate) enum Fault {
    /// The service's own refusal: its error code and message.
    Refused(&'static str, String),
    /// IAM denied the request.
    Denied,
    Storage,
}
fn invalid(message: impl Into<String>) -> Fault {
    Fault::Refused("InvalidInputException", message.into())
}
fn missing(message: impl Into<String>) -> Fault {
    Fault::Refused("ResourceNotFoundException", message.into())
}
fn limit(message: impl Into<String>) -> Fault {
    Fault::Refused("LimitExceededException", message.into())
}
impl From<rusqlite::Error> for Fault {
    fn from(_: rusqlite::Error) -> Self {
        Self::Storage
    }
}
impl From<store::Error> for Fault {
    fn from(error: store::Error) -> Self {
        match error {
            store::Error::Fault(fault) if fault.kind == "limit" => limit(fault.message),
            _ => Self::Storage,
        }
    }
}
impl From<serde_json::Error> for Fault {
    fn from(_: serde_json::Error) -> Self {
        Self::Storage
    }
}
type Result<T> = std::result::Result<T, Fault>;
#[derive(Deserialize)]
struct Series {
    frequency: String,
    start: i64,
    values: BTreeMap<String, Vec<f64>>,
}
#[derive(Serialize)]
struct Saved<'a> {
    frequency: &'a str,
    start: i64,
    values: BTreeMap<String, Vec<Value>>,
}
fn number(n: f64) -> Value {
    if n.fract() == 0.0 && n.abs() < 9007199254740992.0 && n.to_bits() != (-0.0f64).to_bits() {
        json!(n as i64)
    } else {
        json!(n)
    }
}
/// The document of a resource of this Region, by its ARN only.
fn document(tx: &Transaction<'_>, region: &str, kind: &str, arn: &str) -> Result<Value> {
    let doc: Option<String> = tx
        .query_row(
            "SELECT document FROM aws_catalog_resources
             WHERE service='forecast' AND region=? AND kind=? AND arn=?",
            [region, kind, arn],
            |r| r.get(0),
        )
        .optional()?;
    let doc = doc.ok_or_else(|| {
        let kind = match kind {
            "datasetGroup" => "dataset group",
            "datasetImportJob" => "dataset import job",
            kind => kind,
        };
        missing(format!("The {kind} {arn} does not exist."))
    })?;
    Ok(serde_json::from_str(&doc)?)
}
/// Call from the CreateForecast record hook before inserting its owner row.
/// A failure must abort that same transaction, including the deferred FK.
pub(crate) fn generate(
    tx: &Transaction<'_>,
    region: &str,
    owner: &str,
    request: &mut Value,
) -> Result<()> {
    let predictor = request["PredictorArn"]
        .as_str()
        .ok_or(Fault::Storage)?
        .to_owned();
    let doc = document(tx, region, "predictor", &predictor)?;
    let kinds = if request["ForecastTypes"].is_null() {
        &doc["ForecastTypes"]
    } else {
        &request["ForecastTypes"]
    };
    let kinds = kinds
        .as_array()
        .filter(|kinds| !kinds.is_empty())
        .ok_or(Fault::Storage)?
        .iter()
        .map(|s| s.as_str().ok_or(Fault::Storage))
        .collect::<Result<Vec<_>>>()?;
    let horizon = doc["ForecastHorizon"]
        .as_u64()
        .filter(|n| (1..=500).contains(n))
        .ok_or(Fault::Storage)? as usize;
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM aws_forecast_values WHERE owner=?",
        [&predictor],
        |r| r.get(0),
    )?;
    if count == 0 {
        return Err(Fault::Storage);
    }
    if count as usize > 100000 / (kinds.len() * horizon) {
        return Err(limit(
            "The simulator computes at most 100000 values per forecast: items times ForecastHorizon times forecast types.",
        ));
    }
    let mut stmt =
        tx.prepare("SELECT item,data FROM aws_forecast_values WHERE owner=? ORDER BY item")?;
    let mut rows = stmt.query([&predictor])?;
    let mut pending = Vec::new();
    while let Some(row) = rows.next()? {
        let item: String = row.get(0)?;
        let data: Vec<u8> = row.get(1)?;
        let s: Series = serde_json::from_slice(&data)?;
        let observed = s.values.get("observed").ok_or(Fault::Storage)?;
        let start = s
            .start
            .checked_add(observed.len() as i64)
            .ok_or(Fault::Storage)?;
        let values = baseline::forecast(observed, &s.frequency, horizon, &kinds, count as usize)
            .map_err(|_| Fault::Storage)?
            .into_iter()
            .map(|(name, values)| (name, values.into_iter().map(number).collect()))
            .collect();
        pending.push((
            item,
            serde_json::to_vec(&Saved {
                frequency: &s.frequency,
                start,
                values,
            })?,
        ));
    }
    store(tx, owner, pending)?;
    if request["ForecastTypes"].is_null() {
        request["ForecastTypes"] = doc["ForecastTypes"].clone()
    }
    request["DatasetGroupArn"] = doc["DatasetGroupArn"].clone();
    Ok(())
}
const FORMAT: &[time::format_description::BorrowedFormatItem<'static>] =
    format_description!("[year]-[month]-[day]T[hour]:[minute]:[second]");
fn timestamp(frequency: &str, index: i64) -> Result<String> {
    let split = frequency.bytes().take_while(u8::is_ascii_digit).count();
    let (digits, unit) = frequency.split_at(split);
    let n = if digits.is_empty() {
        1
    } else {
        digits.parse::<i64>().map_err(|_| Fault::Storage)?
    };
    if !(1..=99).contains(&n) {
        return Err(Fault::Storage);
    }
    let instant = match unit {
        "M" | "Y" => {
            let month = index
                .checked_mul(if unit == "Y" { 12 } else { n })
                .ok_or(Fault::Storage)?;
            let year = i32::try_from(month.div_euclid(12)).map_err(|_| Fault::Storage)?;
            let m =
                Month::try_from((month.rem_euclid(12) + 1) as u8).map_err(|_| Fault::Storage)?;
            Date::from_calendar_date(year, m, 1)
                .map_err(|_| Fault::Storage)?
                .midnight()
                .assume_utc()
        }
        _ => {
            let (seconds, offset) = match unit {
                "min" if 60 % n == 0 => (60 * n, 0),
                "H" if 24 % n == 0 => (3600 * n, 0),
                "D" if n == 1 => (86400, 0),
                "W" if n == 1 => (604800, 345600),
                _ => return Err(Fault::Storage),
            };
            let unix = index
                .checked_mul(seconds)
                .and_then(|x| x.checked_add(offset))
                .ok_or(Fault::Storage)?;
            OffsetDateTime::from_unix_timestamp(unix).map_err(|_| Fault::Storage)?
        }
    };
    instant.format(FORMAT).map_err(|_| Fault::Storage)
}
pub(crate) fn query(
    tx: &Transaction<'_>,
    region: &str,
    input: &Value,
    allow: impl FnOnce(&str, &str) -> bool,
) -> Result<Value> {
    if input.get("NextToken").is_some() {
        return Err(Fault::Refused(
            "InvalidNextTokenException",
            "The NextToken is not valid: the simulator returns a forecast in one response.".into(),
        ));
    }
    let filters = input["Filters"].as_object();
    let item = filters
        .filter(|filters| filters.len() == 1)
        .and_then(|filters| filters.iter().next())
        .filter(|(key, _)| {
            matches!(
                key.as_str(),
                "item_id" | "workforce_type" | "instance_type" | "metric_name"
            )
        })
        .map(|(key, value)| format!("{key}={}", value.as_str().unwrap_or_default()))
        .ok_or_else(|| {
            invalid(
                "Filters must hold one entry, the item attribute of the target dataset such as item_id: the simulator's baseline has no forecast dimensions.",
            )
        })?;
    let date = |key: &str| match input.get(key) {
        None => Ok(""),
        Some(v) => v
            .as_str()
            .filter(|s| s.len() == 19 && PrimitiveDateTime::parse(s, FORMAT).is_ok())
            .ok_or_else(|| invalid(format!("{key} must have the format yyyy-MM-dd'T'HH:mm:ss."))),
    };
    let (start, end) = (date("StartDate")?, date("EndDate")?);
    if !end.is_empty() && start > end {
        return Err(invalid("StartDate must not be after EndDate."));
    }
    let arn = input["ForecastArn"].as_str().ok_or(Fault::Storage)?;
    if !allow("forecast:QueryForecast", arn) {
        return Err(Fault::Denied);
    }
    document(tx, region, "forecast", arn)?;
    let bytes: Vec<u8> = tx
        .query_row(
            "SELECT data FROM aws_forecast_values WHERE owner=? AND item=?",
            [arn, &item],
            |r| r.get(0),
        )
        .optional()?
        .ok_or_else(|| missing(format!("The forecast has no item with {item}.")))?;
    let series: Series = serde_json::from_slice(&bytes)?;
    let mut predictions = BTreeMap::new();
    for (name, values) in series.values {
        if values.len() > 500 {
            return Err(Fault::Storage);
        }
        let mut points = Vec::new();
        for (i, value) in values.into_iter().enumerate() {
            let at = timestamp(
                &series.frequency,
                series.start.checked_add(i as i64).ok_or(Fault::Storage)?,
            )?;
            if at.as_str() >= start && (end.is_empty() || at.as_str() <= end) {
                points.push(json!({"Timestamp":at,"Value":number(value)}))
            }
        }
        predictions.insert(name, points);
    }
    Ok(json!({"Forecast":{"Predictions":predictions}}))
}

fn store(tx: &Transaction<'_>, owner: &str, pending: Vec<(String, Vec<u8>)>) -> Result<()> {
    for (item, data) in pending {
        if tx.execute(
            "INSERT INTO aws_forecast_values(owner,item,data) VALUES(?,?,?)",
            params![owner, item, data],
        )? != 1
        {
            return Err(Fault::Storage);
        }
    }
    budget(tx)
}
fn budget(tx: &Transaction<'_>) -> Result<()> {
    let bytes:i64=tx.query_row("SELECT (SELECT coalesce(sum(length(data)),0) FROM aws_forecast_objects)+(SELECT coalesce(sum(length(data)),0) FROM aws_forecast_values)",[],|r|r.get(0))?;
    if bytes > 64 << 20 {
        return Err(limit(
            "The simulator keeps at most 64 MiB of imported data, predictors and forecasts; delete some first.",
        ));
    }
    Ok(())
}
