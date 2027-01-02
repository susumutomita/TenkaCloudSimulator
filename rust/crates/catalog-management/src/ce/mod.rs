//! Cost Explorer reports over native local CUR observations.
//! The caller holds one transaction and one policy snapshot throughout.
use crate::budgets::{Fault, Policy, Result, SERVICE, USAGE, measure, require};
use rusqlite::{OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::collections::{BTreeMap, BTreeSet};
use time::{Date, OffsetDateTime, macros::format_description};
mod pages;
mod retained;
pub(crate) mod serve;
pub use pages::Session;
#[derive(Debug, PartialEq)]
pub enum ReportError {
    Service(Fault),
    InvalidPeriod(&'static str),
    RequestChanged,
}
impl From<Fault> for ReportError {
    fn from(e: Fault) -> Self {
        Self::Service(e)
    }
}
const DAY: i64 = 86400;

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Bucket {
    bucket: String,
    region: String,
    bytes: i64,
    tags: BTreeMap<String, String>,
}
fn validate(buckets: &[Bucket]) -> Result<()> {
    let mut seen = BTreeSet::new();
    let mut left = 64_i64 << 30;
    if buckets.len() > 128 {
        return Err(Fault::Storage);
    }
    for b in buckets {
        if b.bucket.is_empty()
            || b.region.is_empty()
            || !seen.insert(&b.bucket)
            || !(0..=left).contains(&b.bytes)
            || b.tags.len() > 50
        {
            return Err(Fault::Storage);
        }
        left -= b.bytes;
    }
    Ok(())
}

/// Why a delivery leaves no observation.
#[derive(Debug, PartialEq)]
pub enum Unrecorded {
    Refused(&'static str),
    Fault(Fault),
}
impl<E: Into<Fault>> From<E> for Unrecorded {
    fn from(error: E) -> Self {
        Self::Fault(error.into())
    }
}

/// Run in the CUR delivery transaction before publication, so a missing
/// permission or a failed file rolls back both the input and the output.
pub fn record(
    tx: &Transaction<'_>,
    at: i64,
    rate: i64,
    allow: &Policy<'_>,
) -> std::result::Result<(), Unrecorded> {
    if !(1..=1_000_000).contains(&rate) {
        return Err(Fault::Invalid.into());
    }
    require(allow, "s3:ListAllMyBuckets", "*")?;
    let mut buckets = Vec::new();
    let usage = measure(tx)?;
    if usage.len() > 128 {
        return Err(Unrecorded::Refused(
            "The local Cost Explorer meter admits 128 measured buckets.",
        ));
    }
    let mut remaining = 64_i64 << 30;
    for (bucket, region, bytes) in usage {
        let arn = format!("arn:aws:s3:::{bucket}");
        require(allow, "s3:ListBucket", &arn)?;
        require(allow, "s3:GetBucketTagging", &arn)?;
        if !(0..=remaining).contains(&bytes) {
            return Err(Unrecorded::Refused(
                "The local Cost Explorer sample exceeds 64 GiB.",
            ));
        }
        remaining -= bytes;
        let mut tags = BTreeMap::new();
        if let Some(text) = tx
            .query_row(
                "SELECT document FROM aws_s3_tags WHERE bucket=?",
                [&bucket],
                |r| r.get::<_, String>(0),
            )
            .optional()?
        {
            let list: Vec<Value> = serde_json::from_str(&text)?;
            if !(1..=50).contains(&list.len()) {
                return Err(Fault::Storage.into());
            }
            for t in list {
                let k = t["Key"].as_str().ok_or(Fault::Storage)?;
                let v = t["Value"].as_str().ok_or(Fault::Storage)?;
                if !(1..=128).contains(&k.chars().count())
                    || v.chars().count() > 256
                    || k.to_ascii_lowercase().starts_with("aws:")
                    || !k.chars().chain(v.chars()).all(|c| {
                        c.is_alphanumeric()
                            || "_.:/=+-@".contains(c)
                            || c.is_whitespace() && !c.is_control()
                    })
                    || tags.insert(k.into(), v.into()).is_some()
                {
                    return Err(Fault::Storage.into());
                }
            }
        }
        buckets.push(Bucket {
            bucket,
            region,
            bytes,
            tags,
        });
    }
    validate(&buckets)?;
    let text = serde_json::to_string(&buckets)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029");
    if text.len() > 1 << 20 {
        return Err(Unrecorded::Refused(
            "The local Cost Explorer sample exceeds its retained metadata bound.",
        ));
    }
    let latest: Option<i64> =
        tx.query_row("SELECT max(observed) FROM aws_ce_observations", [], |r| {
            r.get(0)
        })?;
    if latest.is_some_and(|t| t > at) {
        return Err(Unrecorded::Refused(
            "The Cost Explorer observation clock regressed.",
        ));
    }
    let day = midnight(at)?;
    if tx.execute(
        "INSERT INTO aws_ce_observations VALUES(?,?,?)
        ON CONFLICT(observed) DO UPDATE SET rate=excluded.rate,buckets=excluded.buckets",
        params![at, rate, text],
    )? != 1
    {
        return Err(Fault::Storage.into());
    }
    retained::keep(tx, day)?;
    tx.execute("DELETE FROM aws_ce_observations WHERE observed<? OR
        (observed>=? AND observed NOT IN
         (SELECT observed FROM aws_ce_observations WHERE observed>=? ORDER BY observed DESC LIMIT 2))",[day-30*DAY,day,day])?;
    Ok(())
}
fn midnight(at: i64) -> Result<i64> {
    Ok(OffsetDateTime::from_unix_timestamp(at)
        .map_err(|_| Fault::Invalid)?
        .date()
        .midnight()
        .assume_utc()
        .unix_timestamp())
}
fn date(v: &Value) -> Result<i64> {
    let s = v.as_str().filter(|s| s.len() == 10).ok_or(Fault::Invalid)?;
    Ok(Date::parse(s, format_description!("[year]-[month]-[day]"))
        .map_err(|_| Fault::Invalid)?
        .midnight()
        .assume_utc()
        .unix_timestamp())
}
// Check the exclusive end before the reporting window, as in Go's cePeriod.
fn period(
    input: &Value,
    today: i64,
    forecast: bool,
) -> std::result::Result<(i64, i64), ReportError> {
    use ReportError::InvalidPeriod;
    let start =
        date(&input["Start"]).map_err(|_| InvalidPeriod("TimePeriod.Start must be a UTC date."))?;
    let end = date(&input["End"])
        .ok()
        .filter(|end| *end > start)
        .ok_or(InvalidPeriod(
            "TimePeriod.End must be an exclusive later UTC date.",
        ))?;
    if forecast {
        if start != today || end > today + 7 * DAY {
            return Err(InvalidPeriod(
                "Local forecasts accept UNBLENDED_COST, DAILY and one to seven days starting today.",
            ));
        }
    } else if start < today - 30 * DAY || end > today + DAY {
        return Err(InvalidPeriod(
            "Cost Explorer reads the last 31 UTC days including today.",
        ));
    }
    Ok((start, end))
}

fn interval(at: i64) -> Result<Value> {
    let start = OffsetDateTime::from_unix_timestamp(at)
        .map_err(|_| Fault::Invalid)?
        .date();
    Ok(json!({"Start":start.to_string(),"End":start.next_day().ok_or(Fault::Invalid)?.to_string()}))
}
fn usd(micros: i64, divisor: i64) -> String {
    let units = micros * (10 / divisor);
    let decimals = units % 10_000_000;
    let whole = units / 10_000_000;
    if decimals == 0 {
        whole.to_string()
    } else {
        format!("{whole}.{decimals:07}")
            .trim_end_matches('0')
            .to_owned()
    }
}
fn strings(v: &Value, limit: usize) -> Result<Vec<&str>> {
    let mut out = Vec::new();
    for entry in v
        .as_array()
        .filter(|v| (1..=limit).contains(&v.len()))
        .ok_or(Fault::Invalid)?
    {
        let s = entry
            .as_str()
            .filter(|s| s.len() <= 256)
            .ok_or(Fault::Invalid)?;
        if out.contains(&s) {
            return Err(Fault::Invalid);
        }
        out.push(s)
    }
    Ok(out)
}
fn dimension(s: &str) -> bool {
    matches!(s, "SERVICE" | "USAGE_TYPE" | "REGION" | "LINKED_ACCOUNT")
}
fn value<'a>(b: &'a Bucket, account: &'a str, tag: bool, key: &str) -> Option<&'a str> {
    if tag {
        return b.tags.get(key).map(String::as_str);
    }
    match key {
        "SERVICE" => Some(SERVICE),
        "USAGE_TYPE" => Some(USAGE),
        "REGION" => Some(&b.region),
        "LINKED_ACCOUNT" => Some(account),
        _ => None,
    }
}
struct Filter<'a> {
    tag: bool,
    key: &'a str,
    values: Vec<&'a str>,
}
fn filters(input: &Value) -> Result<Vec<Filter<'_>>> {
    let Some(expr) = input.get("Filter") else {
        return Ok(vec![]);
    };
    let terms = if let Some(and) = expr.get("And") {
        if expr.as_object().map(|v| v.len()) != Some(1) {
            return Err(Fault::Invalid);
        }
        and.as_array()
            .filter(|v| (2..=4).contains(&v.len()))
            .ok_or(Fault::Invalid)?
            .as_slice()
    } else {
        std::slice::from_ref(expr)
    };
    terms
        .iter()
        .map(|term| {
            if term.as_object().map(|v| v.len()) != Some(1) {
                return Err(Fault::Invalid);
            }
            let tag = term.get("Tags").is_some();
            let obj = &term[if tag { "Tags" } else { "Dimensions" }];
            if obj.as_object().is_none_or(|m| {
                m.keys()
                    .any(|k| !matches!(k.as_str(), "Key" | "Values" | "MatchOptions"))
            }) {
                return Err(Fault::Invalid);
            }
            let key = obj["Key"]
                .as_str()
                .filter(|k| !k.is_empty() && k.len() <= 128 && (tag || dimension(k)))
                .ok_or(Fault::Invalid)?;
            if obj
                .get("MatchOptions")
                .is_some_and(|o| *o != json!(["EQUALS"]))
            {
                return Err(Fault::Invalid);
            }
            Ok(Filter {
                tag,
                key,
                values: strings(&obj["Values"], 16)?,
            })
        })
        .collect()
}
#[derive(Default)]
struct Amount {
    bytes: i64,
    micros: i64,
}
impl Amount {
    fn metrics(&self, keys: &[&str]) -> Value {
        let mut output = json!({});
        for k in keys {
            output[*k] = if *k == "UsageQuantity" {
                json!({"Amount":self.bytes.to_string(),"Unit":"Bytes"})
            } else {
                json!({"Amount":usd(self.micros,1),"Unit":"USD"})
            }
        }
        output
    }
}
#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Sample {
    at: i64,
    rate: i64,
    buckets: Vec<Bucket>,
}
fn read(
    tx: &Transaction<'_>,
    start: i64,
    end: i64,
    forecast: bool,
) -> Result<BTreeMap<i64, Sample>> {
    let mut stmt=tx.prepare("SELECT observed,rate,buckets FROM aws_ce_observations WHERE observed>=? AND observed<? ORDER BY observed")?;
    let mut rows = stmt.query([start, end])?;
    let mut result = BTreeMap::new();
    while let Some(row) = rows.next()? {
        let at: i64 = row.get(0)?;
        let rate = row.get(1)?;
        let buckets: Vec<Bucket> = serde_json::from_str(&row.get::<_, String>(2)?)?;
        validate(&buckets)?;
        if !(1..=1_000_000).contains(&rate) {
            return Err(Fault::Storage);
        }
        result.insert(
            if forecast { at } else { midnight(at)? },
            Sample { at, rate, buckets },
        );
        if forecast && result.len() > 2 {
            result.pop_first();
        }
    }
    Ok(result)
}

pub fn report(
    tx: &Transaction<'_>,
    account: &str,
    now: i64,
    enabled: bool,
    op: &str,
    input: &Value,
    allow: &Policy<'_>,
) -> Result<Value> {
    Reports {
        account,
        now,
        enabled,
        session: None,
        allow,
    }
    .query(tx, op, input)
    .map_err(|err| match err {
        ReportError::Service(fault) => fault,
        ReportError::InvalidPeriod(_) => Fault::Invalid,
        ReportError::RequestChanged => Fault::InvalidToken,
    })
}
/// One provider-owned authorization snapshot for the full observation set.
/// A session is required for any query that needs a continuation token.
pub struct Reports<'a> {
    pub account: &'a str,
    pub now: i64,
    pub enabled: bool,
    pub session: Option<Session<'a>>,
    pub allow: &'a Policy<'a>,
}
impl Reports<'_> {
    pub fn query(
        &self,
        tx: &Transaction<'_>,
        op: &str,
        input: &Value,
    ) -> std::result::Result<Value, ReportError> {
        let (account, now, enabled, allow) = (self.account, self.now, self.enabled, self.allow);
        let primary = format!("arn:aws:billing::{account}:billingview/primary");
        let view = input["BillingViewArn"].as_str().unwrap_or(&primary);
        require(allow, &format!("ce:{op}"), view)?;
        if view != primary {
            return Err(Fault::Missing.into());
        }

        let today = midnight(now)?;
        let forecast = op == "GetCostForecast";
        let (start, end) = period(&input["TimePeriod"], today, forecast)?;
        if forecast
            && (input["Metric"] != "UNBLENDED_COST"
                || input.get("PredictionIntervalLevel").is_some())
        {
            return Err(Fault::Invalid.into());
        }
        let filters = filters(input)?;
        let mut groups = Vec::new();
        let mut metrics = Vec::new();
        let dim = input["Dimension"].as_str().unwrap_or_default();
        let search = input["SearchString"]
            .as_str()
            .unwrap_or_default()
            .to_lowercase();
        let tag_key = input["TagKey"].as_str();
        match op {
            "GetCostAndUsage" | "GetCostForecast" => {
                if input["Granularity"] != "DAILY" {
                    return Err(Fault::Invalid.into());
                }
                if !forecast {
                    metrics = strings(&input["Metrics"], 2)?;
                    if metrics
                        .iter()
                        .any(|k| !matches!(*k, "UsageQuantity" | "UnblendedCost"))
                    {
                        return Err(Fault::Invalid.into());
                    }
                    if let Some(g) = input.get("GroupBy") {
                        for item in g
                            .as_array()
                            .filter(|g| g.len() <= 2)
                            .ok_or(Fault::Invalid)?
                        {
                            let tag = item["Type"] == "TAG";
                            let key = item["Key"].as_str().ok_or(Fault::Invalid)?;
                            if key.is_empty()
                                || key.len() > 128
                                || groups.contains(&(tag, key))
                                || !tag
                                    && (item["Type"] != "DIMENSION"
                                        || !dimension(key)
                                        || key == "REGION")
                            {
                                return Err(Fault::Invalid.into());
                            }
                            groups.push((tag, key));
                        }
                    }
                }
            }
            "GetTags" | "GetDimensionValues" => {
                if op == "GetDimensionValues"
                    && (!dimension(dim)
                        || input.get("Context").is_some_and(|s| s != "COST_AND_USAGE"))
                    || input.get("SortBy").is_some()
                    || op == "GetTags" && input.get("MaxResults").is_some()
                    || tag_key.is_some_and(|k| k.is_empty() || k.len() > 128)
                    || input["SearchString"]
                        .as_str()
                        .is_some_and(|s| s.len() > 256)
                    || search.contains('\0')
                {
                    return Err(Fault::Invalid.into());
                }
            }
            _ => return Err(Fault::Unsupported.into()),
        }
        if !enabled {
            return Err(Fault::Unavailable.into());
        }
        require(allow, "s3:ListAllMyBuckets", "*")?;
        let samples = if forecast {
            read(tx, now - 7 * DAY, now + 1, true)?
        } else {
            read(tx, start, end.min(now + 1), false)?
        };
        if samples.len()
            != if forecast {
                2
            } else {
                ((end - start) / DAY) as usize
            }
        {
            return Err(Fault::Unavailable.into());
        }
        let tags = op == "GetTags" || filters.iter().any(|f| f.tag) || groups.iter().any(|g| g.0);
        let mut checked = BTreeSet::new();
        // Page boundaries and filters must never reduce the required permissions.
        for sample in samples.values() {
            for b in &sample.buckets {
                if checked.insert(b.bucket.clone()) {
                    let arn = format!("arn:aws:s3:::{}", b.bucket);
                    require(allow, "s3:ListBucket", &arn)?;
                    if tags {
                        require(allow, "s3:GetBucketTagging", &arn)?
                    }
                }
            }
        }
        let daily = if op == "GetCostAndUsage" {
            Some(pages::select(
                self.session.as_ref(),
                op,
                input,
                &samples,
                samples.len(),
            )?)
        } else {
            None
        };
        let mut suggestions = BTreeSet::new();
        let mut results = Vec::new();
        let mut pair = 0;
        for (index, (&day, sample)) in samples.iter().enumerate() {
            if daily.as_ref().is_some_and(|p| !p.range.contains(&index)) {
                continue;
            }
            let mut total = Amount::default();
            let mut grouped = BTreeMap::new();
            for b in &sample.buckets {
                if !filters
                    .iter()
                    .all(|f| value(b, account, f.tag, f.key).is_some_and(|s| f.values.contains(&s)))
                {
                    continue;
                }
                let keys: Vec<String> = groups
                    .iter()
                    .map(|&(tag, key)| {
                        let s = value(b, account, tag, key).unwrap_or_default();
                        if tag { format!("{key}${s}") } else { s.into() }
                    })
                    .collect();
                let group = grouped.entry(keys).or_insert_with(Amount::default);
                for a in [&mut total, group] {
                    a.bytes += b.bytes;
                    a.micros += b.bytes * sample.rate;
                }
                if op == "GetDimensionValues" {
                    suggestions.insert(
                        value(b, account, false, dim)
                            .ok_or(Fault::Invalid)?
                            .to_owned(),
                    );
                }
                if op == "GetTags" {
                    if let Some(k) = tag_key {
                        if let Some(v) = b.tags.get(k) {
                            suggestions.insert(v.clone());
                        }
                    } else {
                        suggestions.extend(b.tags.keys().cloned());
                    }
                }
            }
            if forecast {
                pair += total.micros;
            }
            if op == "GetCostAndUsage" {
                let mut day_result = json!({"TimePeriod":interval(day)?,"Estimated":day==today});
                if groups.is_empty() {
                    day_result["Total"] = total.metrics(&metrics)
                } else {
                    day_result["Total"] = json!({});
                    day_result["Groups"] = Value::Array(
                        grouped
                            .into_iter()
                            .map(|(keys, a)| json!({"Keys":keys,"Metrics":a.metrics(&metrics)}))
                            .collect(),
                    );
                }
                results.push(day_result)
            }
        }
        if forecast {
            let mut t = start;
            while t < end {
                results.push(json!({"TimePeriod":interval(t)?,"MeanValue":usd(pair,2)}));
                t += DAY
            }
            return Ok(
                json!({"ForecastResultsByTime":results,"Total":{"Amount":usd(pair*((end-start)/DAY),2),"Unit":"USD"}}),
            );
        }
        if let Some(page) = daily {
            let mut out = json!({"ResultsByTime":results});
            if let Some(token) = page.next {
                out["NextPageToken"] = json!(token)
            }
            if !groups.is_empty() {
                out["GroupDefinitions"] = input["GroupBy"].clone()
            }
            return Ok(out);
        }
        suggestions.retain(|s| s.to_lowercase().contains(&search));
        let page = pages::select(
            self.session.as_ref(),
            op,
            input,
            &samples,
            suggestions.len(),
        )?;
        let mut out = json!({"TotalSize":suggestions.len(),"ReturnSize":page.range.len()});
        if let Some(token) = page.next {
            out["NextPageToken"] = json!(token)
        }
        let suggestions: Vec<_> = suggestions
            .into_iter()
            .skip(page.range.start)
            .take(page.range.len())
            .collect();
        if op == "GetTags" {
            out["Tags"] = json!(suggestions)
        } else {
            out["DimensionValues"] = Value::Array(
                suggestions
                    .into_iter()
                    .map(|v| json!({"Value":v}))
                    .collect(),
            )
        }
        Ok(out)
    }
}

#[cfg(test)]
mod storage_tests;
