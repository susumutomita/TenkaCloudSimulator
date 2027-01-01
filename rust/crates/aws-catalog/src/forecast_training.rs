//! Target series hooks after request validation, IAM, role and S3 checks.
//! The caller must abort the owner transaction on any error.
use super::{Fault, Result, Saved, budget, document, forecast_baseline, number, store};
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use time::{Date, PrimitiveDateTime, macros::format_description};

struct Schema<'a> {
    item: &'static str,
    columns: &'a [Value],
    key: usize,
    date: usize,
    value: usize,
}
fn schema(dataset: &Value) -> Result<Schema<'_>> {
    if dataset["DatasetType"] != "TARGET_TIME_SERIES" {
        return Err(Fault::InvalidInput);
    }
    let (item, target) = match dataset["Domain"].as_str().unwrap_or_default() {
        "RETAIL" | "INVENTORY_PLANNING" => ("item_id", "demand"),
        "CUSTOM" => ("item_id", "target_value"),
        "EC2_CAPACITY" => ("instance_type", "number_of_instances"),
        "WORK_FORCE" => ("workforce_type", "workforce_demand"),
        "WEB_TRAFFIC" => ("item_id", "value"),
        "METRICS" => ("metric_name", "metric_value"),
        _ => return Err(Fault::InvalidInput),
    };
    let columns = dataset["Schema"]["Attributes"]
        .as_array()
        .ok_or(Fault::Storage)?;
    let (mut key, mut date, mut value) = (None, None, None);
    for (i, c) in columns.iter().enumerate() {
        let name = &c["AttributeName"];
        match c["AttributeType"].as_str() {
            Some("string") if name == item && key.is_none() => key = Some(i),
            Some("timestamp") if name == "timestamp" && date.is_none() => date = Some(i),
            Some("float" | "integer") if name == target && value.is_none() => value = Some(i),
            Some("string") => (),
            _ => return Err(Fault::InvalidInput),
        }
    }
    Ok(Schema {
        item,
        columns,
        key: key.ok_or(Fault::InvalidInput)?,
        date: date.ok_or(Fault::InvalidInput)?,
        value: value.ok_or(Fault::InvalidInput)?,
    })
}
// Control characters including embedded newlines are invalid in every field.
fn fields(mut line: &str, width: usize) -> Result<Vec<String>> {
    let mut result = Vec::new();
    loop {
        if result.len() >= width && width != 0 {
            return Err(Fault::InvalidInput);
        }
        let (value, rest) = if let Some(s) = line.strip_prefix('"') {
            let mut tail = s;
            loop {
                let (_, after) = tail.split_once('"').ok_or(Fault::InvalidInput)?;
                if let Some(next) = after.strip_prefix('"') {
                    tail = next;
                    continue;
                }
                break (s[..s.len() - after.len() - 1].replace("\"\"", "\""), after);
            }
        } else {
            let end = line.find(',').unwrap_or(line.len());
            if line[..end].contains('"') {
                return Err(Fault::InvalidInput);
            }
            (line[..end].to_owned(), &line[end..])
        };
        if width != 0 && value.chars().any(char::is_control) {
            return Err(Fault::InvalidInput);
        }
        result.push(value);
        if rest.is_empty() {
            break;
        }
        line = rest.strip_prefix(',').ok_or(Fault::InvalidInput)?;
    }
    if width != 0 && result.len() != width {
        return Err(Fault::InvalidInput);
    }
    Ok(result)
}
// Go time.Parse accepts a fractional suffix even with a seconds-only
// layout. Training identities and period indices use whole Unix seconds.
fn timestamp(s: &str, format: &str) -> Option<PrimitiveDateTime> {
    match format {
        "yyyy-MM-dd" => Date::parse(s, format_description!("[year]-[month]-[day]"))
            .ok()
            .map(Date::midnight),
        "" | "yyyy-MM-dd HH:mm:ss" => {
            let whole = if let Some((base, suffix)) = s.split_once(['.', ',']) {
                if suffix.is_empty() || !suffix.bytes().all(|b| b.is_ascii_digit()) {
                    return None;
                }
                base
            } else {
                s
            };
            PrimitiveDateTime::parse(
                whole,
                format_description!("[year]-[month]-[day] [hour]:[minute]:[second]"),
            )
            .ok()
        }
        _ => None,
    }
}
fn parse(
    data: &[u8],
    format: &str,
    s: &Schema<'_>,
    mut record: impl FnMut(Vec<String>, PrimitiveDateTime, f64),
) -> Result<i64> {
    if data.len() > 1 << 20 {
        return Err(Fault::Limit);
    }
    let text = std::str::from_utf8(data).map_err(|_| Fault::InvalidInput)?;
    let mut rows = 0;
    for line in text
        .trim_start_matches('\u{feff}')
        .lines()
        .filter(|l| !l.is_empty())
    {
        let row = fields(line, s.columns.len())?;
        if row
            .iter()
            .enumerate()
            .any(|(i, v)| i != s.value && v.is_empty())
        {
            return Err(Fault::InvalidInput);
        }
        let at = timestamp(&row[s.date], format).ok_or(Fault::InvalidInput)?;
        let raw = &row[s.value];
        let n = if raw.is_empty() {
            0.
        } else if s.columns[s.value]["AttributeType"] == "integer" {
            raw.parse::<i64>().map_err(|_| Fault::InvalidInput)? as f64
        } else {
            raw.parse::<f64>().map_err(|_| Fault::InvalidInput)?
        };
        if n.is_infinite() {
            return Err(Fault::InvalidInput);
        }
        record(row, at, if n.is_nan() { 0. } else { n });
        rows += 1;
    }
    if rows == 0 {
        return Err(Fault::InvalidInput);
    }
    Ok(rows)
}

/// Persist the locally authorized object in the import job transaction.
/// Returns DataSize in decimal GB. The caller owns job status and statistics.
pub fn import(
    tx: &Transaction<'_>,
    region: &str,
    dataset: &str,
    job: &str,
    format: &str,
    incremental: bool,
    data: &[u8],
) -> Result<f64> {
    let doc = document(tx, region, "dataset", dataset)?;
    if data.len() > 1 << 20 {
        return Err(Fault::Limit);
    }
    schema(&doc)?;
    let (count, _) = jobs::statistics(&doc, format, data).map_err(|_| Fault::InvalidInput)?;
    save_import(tx, &doc, job, format, incremental, data, (dataset, count))?.ok_or(Fault::Limit)
}

#[path = "forecast_jobs.rs"]
pub mod jobs;
#[path = "forecast_statistics.rs"]
mod statistics;

fn save_import(
    tx: &Transaction<'_>,
    doc: &Value,
    job: &str,
    format: &str,
    incremental: bool,
    data: &[u8],
    (dataset, count): (&str, i64),
) -> Result<Option<f64>> {
    let previous: i64 = if incremental {
        tx.query_row(
            "SELECT coalesce((SELECT bytes FROM aws_forecast_data WHERE dataset=?),0)",
            [dataset],
            |r| r.get(0),
        )?
    } else {
        0
    };
    let size = previous
        .checked_add(data.len() as i64)
        .ok_or(Fault::Storage)?;
    if doc["DatasetType"] == "TARGET_TIME_SERIES" {
        if size > 8 << 20 {
            return Ok(None);
        }
        if !incremental {
            tx.execute(
                "DELETE FROM aws_forecast_objects WHERE dataset=?",
                [dataset],
            )?;
        }
        if tx.execute(
            "INSERT INTO aws_forecast_objects(dataset,job,format,data) VALUES(?,?,?,?)",
            params![dataset, job, format, data],
        )? != 1
        {
            return Err(Fault::Storage);
        }
        budget(tx)?;
    }
    if tx.execute(
        "INSERT INTO aws_forecast_data(dataset,bytes,rows) VALUES(?,?,?)
         ON CONFLICT(dataset) DO UPDATE SET bytes=excluded.bytes,
         rows=CASE WHEN ? THEN aws_forecast_data.rows+excluded.rows ELSE excluded.rows END",
        params![dataset, size, count, incremental],
    )? != 1
    {
        return Err(Fault::Storage);
    }
    Ok(Some(size as f64 / 1e9))
}

fn unit(f: &str) -> Result<(&str, i64)> {
    let (digits, u) = f.split_at(f.bytes().take_while(u8::is_ascii_digit).count());
    let n = if digits.is_empty() {
        1
    } else {
        digits.parse().map_err(|_| Fault::InvalidInput)?
    };
    if !(1..=99).contains(&n) {
        return Err(Fault::InvalidInput);
    }
    Ok((u, n))
}
fn seconds(f: &str) -> Result<i64> {
    let (u, n) = unit(f)?;
    Ok(n * match u {
        "min" => 60,
        "H" => 3600,
        "D" => 86400,
        "W" => 604800,
        "M" => 2629746,
        "Y" => 31556952,
        _ => return Err(Fault::InvalidInput),
    })
}
#[derive(Default)]
struct Records {
    positions: BTreeMap<Vec<String>, usize>,
    entries: Vec<(String, i64, f64)>,
}
impl Records {
    fn add(
        &mut self,
        s: &Schema<'_>,
        mut row: Vec<String>,
        at: PrimitiveDateTime,
        n: f64,
        index: i64,
    ) {
        let item = format!("{}={}", s.item, row[s.key]);
        row[s.date] = at.assume_utc().unix_timestamp().to_string();
        row[s.value].clear();
        let pos = self.positions.entry(row).or_insert(self.entries.len());
        if *pos == self.entries.len() {
            self.entries.push((item, index, n))
        } else {
            self.entries[*pos] = (item, index, n)
        }
    }
    fn series(self, f: &str, horizon: i64) -> Result<Vec<(String, Vec<u8>)>> {
        let mut sums = BTreeMap::<String, BTreeMap<i64, f64>>::new();
        let (mut first, mut last) = (i64::MAX, i64::MIN);
        for (item, index, n) in self.entries {
            *sums.entry(item).or_default().entry(index).or_default() += n;
            first = first.min(index);
            last = last.max(index);
        }
        if first > last || horizon * 3 > last - first + 1 {
            return Err(Fault::InvalidInput);
        }
        let mut pending = Vec::new();
        let mut total = 0;
        for (item, values) in sums {
            let start = *values.keys().next().ok_or(Fault::Storage)?;
            let length = last - start + 1;
            total += length;
            if total > 100000 {
                return Err(Fault::Limit);
            }
            let mut observed = vec![json!(0); length as usize];
            for (index, n) in values {
                if !n.is_finite() || n.abs() > 1e300 {
                    return Err(Fault::InvalidInput);
                }
                observed[(index - start) as usize] = number(n);
            }
            pending.push((
                item,
                serde_json::to_vec(&Saved {
                    frequency: f,
                    start,
                    values: BTreeMap::from([("observed".into(), observed)]),
                })?,
            ));
        }
        Ok(pending)
    }
}
/// CreatePredictor record hook, before inserting the owner in the same transaction.
pub fn train(tx: &Transaction<'_>, region: &str, owner: &str, req: &mut Value) -> Result<()> {
    if req["AlgorithmArn"]
        != "arn:aws:forecast:::algorithm/TenkaCloudSimulator-Seasonal-Empirical-Baseline"
        || req["PerformAutoML"] == true
        || req["PerformHPO"] == true
    {
        return Err(Fault::InvalidInput);
    }
    // The catalog adds the ARN, timestamps, status and IsAutoPredictor.
    for (object, allowed) in [
        (
            &*req,
            &[
                "PredictorName",
                "AlgorithmArn",
                "ForecastHorizon",
                "ForecastTypes",
                "PerformAutoML",
                "PerformHPO",
                "InputDataConfig",
                "FeaturizationConfig",
                "Tags",
                "PredictorArn",
                "CreationTime",
                "LastModificationTime",
                "Status",
                "IsAutoPredictor",
            ][..],
        ),
        (&req["InputDataConfig"], &["DatasetGroupArn"][..]),
        (&req["FeaturizationConfig"], &["ForecastFrequency"][..]),
    ] {
        if object
            .as_object()
            .ok_or(Fault::InvalidInput)?
            .keys()
            .any(|k| !allowed.contains(&k.as_str()))
        {
            return Err(Fault::InvalidInput);
        }
    }
    if let Some(types) = req.get("ForecastTypes") {
        let kinds = types
            .as_array()
            .filter(|v| (1..=5).contains(&v.len()))
            .ok_or(Fault::InvalidInput)?;
        let mut seen = std::collections::BTreeSet::new();
        for kind in kinds {
            let (key, _) = forecast_baseline::quantile(kind.as_str().ok_or(Fault::InvalidInput)?)
                .map_err(|_| Fault::InvalidInput)?;
            if !seen.insert(key) {
                return Err(Fault::InvalidInput);
            }
        }
    }
    let group = req["InputDataConfig"]["DatasetGroupArn"]
        .as_str()
        .ok_or(Fault::InvalidInput)?;
    let f = req["FeaturizationConfig"]["ForecastFrequency"]
        .as_str()
        .ok_or(Fault::InvalidInput)?;
    let horizon = req["ForecastHorizon"]
        .as_i64()
        .filter(|h| (1..=500).contains(h))
        .ok_or(Fault::InvalidInput)?;
    forecast_baseline::season(f).map_err(|_| Fault::InvalidInput)?;
    let (u, n) = unit(f)?;
    let duration = seconds(f)?;
    let g = document(tx, region, "datasetGroup", group)?;
    let dataset = g["DatasetArns"]
        .as_array()
        .filter(|a| a.len() == 1)
        .and_then(|a| a[0].as_str())
        .ok_or(Fault::InvalidInput)?;
    let doc = document(tx, region, "dataset", dataset)?;
    if let Some(freq) = doc["DataFrequency"].as_str().filter(|v| !v.is_empty())
        && seconds(freq)? > duration
    {
        return Err(Fault::InvalidInput);
    }
    let s = schema(&doc)?;
    let mut remaining: i64 = tx.query_row(
        "SELECT coalesce((SELECT bytes FROM aws_forecast_data WHERE dataset=?),0)",
        [dataset],
        |r| r.get(0),
    )?;
    if !(1..=8 << 20).contains(&remaining) {
        return Err(Fault::InvalidInput);
    }
    let mut stmt =
        tx.prepare("SELECT job,format,data FROM aws_forecast_objects WHERE dataset=? ORDER BY id")?;
    let mut objects = stmt.query([dataset])?;
    let mut jobs = Vec::new();
    let mut records = Records::default();
    while let Some(object) = objects.next()? {
        let data: Vec<u8> = object.get(2)?;
        remaining -= data.len() as i64;
        if remaining < 0 {
            return Err(Fault::Storage);
        }
        jobs.push(object.get::<_, String>(0)?);
        parse(&data, &object.get::<_, String>(1)?, &s, |row, at, value| {
            let index = match u {
                "M" | "Y" => (i64::from(at.year()) * 12 + at.month() as i64 - 1)
                    .div_euclid(if u == "Y" { 12 } else { n }),
                _ => (at.assume_utc().unix_timestamp() - if u == "W" { 345600 } else { 0 })
                    .div_euclid(duration),
            };
            records.add(&s, row, at, value, index)
        })
        .map_err(|_| Fault::Storage)?;
    }
    if remaining != 0 {
        return Err(Fault::InvalidInput);
    }
    store(tx, owner, records.series(f, horizon)?)?;
    req["DatasetGroupArn"] = json!(group);
    req["DatasetImportJobArns"] = json!(jobs);
    Ok(())
}

#[test]
fn fractional_imports_keep_whole_second_identity() {
    let doc = json!({"Domain":"RETAIL","DatasetType":"TARGET_TIME_SERIES","Schema":{"Attributes":[{"AttributeName":"item_id","AttributeType":"string"},{"AttributeName":"timestamp","AttributeType":"timestamp"},{"AttributeName":"demand","AttributeType":"float"}]}});
    let bytes = b"a,1970-01-01 00:00:01.123,1\na,\"1970-01-01 00:00:01,1234567890\",2";
    assert_eq!(jobs::statistics(&doc, "", bytes).unwrap().0, 2);
    let s = schema(&doc).unwrap();
    let mut r = Records::default();
    parse(bytes, "", &s, |row, at, n| {
        r.add(&s, row, at, n, at.assume_utc().unix_timestamp())
    })
    .unwrap();
    assert_eq!(r.entries, vec![("item_id=a".to_string(), 1, 2.)]);
}
