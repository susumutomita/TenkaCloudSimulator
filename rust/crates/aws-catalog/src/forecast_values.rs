//! Catalog hooks for CreateForecast (inside the authorized owner transaction)
//! and QueryForecast (after model validation, before reading the owner).
use super::forecast_baseline;
use rusqlite::{OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use time::{Date, Month, OffsetDateTime, PrimitiveDateTime, macros::format_description};

#[derive(Debug, PartialEq)]
pub enum Fault {
    InvalidInput,
    AlreadyExists,
    ResourceInUse,
    InvalidNextToken,
    Denied,
    NotFound,
    Limit,
    Storage,
}
impl From<rusqlite::Error> for Fault {
    fn from(_: rusqlite::Error) -> Self {
        Self::Storage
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
fn document(tx: &Transaction<'_>, region: &str, kind: &str, arn: &str) -> Result<Value> {
    let doc:String=tx.query_row("SELECT document FROM aws_catalog_resources WHERE service='forecast' AND region=? AND kind=? AND arn=?", [region,kind,arn],|r|r.get(0)).optional()?.ok_or(Fault::NotFound)?;
    Ok(serde_json::from_str(&doc)?)
}
/// Call from the CreateForecast record hook before inserting its owner row.
/// A failure must abort that same transaction, including the deferred FK.
pub fn generate(
    tx: &Transaction<'_>,
    region: &str,
    owner: &str,
    request: &mut Value,
) -> Result<()> {
    let predictor = request["PredictorArn"]
        .as_str()
        .ok_or(Fault::InvalidInput)?
        .to_owned();
    let doc = document(tx, region, "predictor", &predictor)?;
    let kinds = if request["ForecastTypes"].is_null() {
        &doc["ForecastTypes"]
    } else {
        &request["ForecastTypes"]
    };
    let kinds = kinds
        .as_array()
        .ok_or(Fault::InvalidInput)?
        .iter()
        .map(|s| s.as_str().ok_or(Fault::InvalidInput))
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
    if !(1..=5).contains(&kinds.len()) {
        return Err(Fault::InvalidInput);
    }
    if count as usize > 100000 / (kinds.len() * horizon) {
        return Err(Fault::Limit);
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
        let values =
            forecast_baseline::forecast(observed, &s.frequency, horizon, &kinds, count as usize)
                .map_err(|e| match e {
                    forecast_baseline::Error::Types => Fault::InvalidInput,
                    forecast_baseline::Error::Limit => Fault::Limit,
                    _ => Fault::Storage,
                })?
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
pub fn query(
    tx: &Transaction<'_>,
    region: &str,
    input: &Value,
    allow: impl FnOnce(&str, &str) -> bool,
) -> Result<Value> {
    if input.get("NextToken").is_some() {
        return Err(Fault::InvalidNextToken);
    }
    let filters = input["Filters"]
        .as_object()
        .filter(|m| m.len() == 1)
        .ok_or(Fault::InvalidInput)?;
    let (key, value) = filters.iter().next().ok_or(Fault::InvalidInput)?;
    if !matches!(
        key.as_str(),
        "item_id" | "workforce_type" | "instance_type" | "metric_name"
    ) {
        return Err(Fault::InvalidInput);
    }
    let item = format!("{key}={}", value.as_str().ok_or(Fault::InvalidInput)?);
    let date = |key: &str| match input.get(key) {
        None => Ok(""),
        Some(v) => v
            .as_str()
            .filter(|s| s.len() == 19 && PrimitiveDateTime::parse(s, FORMAT).is_ok())
            .ok_or(Fault::InvalidInput),
    };
    let (start, end) = (date("StartDate")?, date("EndDate")?);
    if !end.is_empty() && start > end {
        return Err(Fault::InvalidInput);
    }
    let arn = input["ForecastArn"].as_str().ok_or(Fault::InvalidInput)?;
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
        .ok_or(Fault::NotFound)?;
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

// The existing storage test includes these modules before catalog registration.
#[path = "../../rules/src/aws/forecast.rs"]
mod dataset_rules;
#[path = "../../catalog-ml/src/forecast/datasets.rs"]
pub mod datasets;

#[path = "forecast_training.rs"]
pub mod training;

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
        return Err(Fault::Limit);
    }
    Ok(())
}
