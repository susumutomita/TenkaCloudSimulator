//! CreateDatasetImportJob after official shape, path, role ARN, reserved tag
//! and supported-option validation. Abort the entire transaction on Err.
//! Only service-level import failures commit a CREATE_FAILED job.
use super::{Fault, Result, document, fields, save_import, statistics::Column};
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use time::{Date, PrimitiveDateTime, macros::format_description};

pub(super) fn statistics(
    doc: &Value,
    format: &str,
    data: &[u8],
) -> std::result::Result<(i64, Value), String> {
    if data.len() > 1 << 20 {
        return Err("Object exceeds 1 MiB.".into());
    }
    let attributes = doc["Schema"]["Attributes"]
        .as_array()
        .filter(|a| !a.is_empty())
        .ok_or("The dataset has no schema attributes.")?;
    let mut names = Vec::new();
    let mut columns = Vec::new();
    for attr in attributes {
        let name = attr["AttributeName"]
            .as_str()
            .ok_or("Missing attribute name.")?;
        let kind = attr["AttributeType"]
            .as_str()
            .ok_or("Missing attribute type.")?;
        if kind == "geolocation" {
            return Err(format!(
                "Attribute {name} is a geolocation, which the simulator does not import."
            ));
        }
        names.push(name);
        columns.push((kind, Column::default()));
    }
    let text =
        std::str::from_utf8(data).map_err(|_| "The object is not valid CSV: invalid UTF-8.")?;
    let mut count = 0;
    for (i, line) in text
        .strip_prefix('\u{feff}')
        .unwrap_or(text)
        .lines()
        .enumerate()
    {
        if line.is_empty() {
            continue;
        }
        let line_no = i + 1;
        let row = fields(line, 0)
            .map_err(|_| format!("The object is not valid CSV: parse error on line {line_no}."))?;
        if row.len() != columns.len() {
            return Err(format!(
                "Line {line_no} has {} fields; the dataset schema has {} attributes in this order: {}.",
                row.len(),
                names.len(),
                names.join(", ")
            ));
        }
        for ((kind, column), (name, s)) in columns.iter_mut().zip(names.iter().zip(row)) {
            let prefix = || format!("Line {line_no}, attribute {name}");
            if s.chars().any(char::is_control) {
                return Err(format!("{} holds a control character.", prefix()));
            }
            column.observe(kind, &s).map_err(|e| {
                format!(
                    "{}{}{e}",
                    prefix(),
                    if e.starts_with(':') { "" } else { " " }
                )
            })?;
            if *kind == "timestamp" {
                let date = format == "yyyy-MM-dd";
                let valid = if date {
                    Date::parse(&s, format_description!("[year]-[month]-[day]")).is_ok()
                } else {
                    PrimitiveDateTime::parse(
                        &s,
                        format_description!("[year]-[month]-[day] [hour]:[minute]:[second]"),
                    )
                    .is_ok()
                };
                if !valid {
                    return Err(format!(
                        "{}: {s:?} does not have the timestamp format {}.",
                        prefix(),
                        if date { format } else { "yyyy-MM-dd HH:mm:ss" }
                    ));
                }
            }
        }
        count += 1;
    }
    if count == 0 {
        return Err("The object holds no rows.".into());
    }
    let mut result = json!({});
    for (name, (_, column)) in names.into_iter().zip(columns) {
        result[name] = column.output()
    }
    Ok((count, result))
}

/// Supplied by the trusted local role/S3 bridge after a bounded read.
pub enum Source {
    Untrusted,
    Denied,
    Missing,
    Bytes(Vec<u8>),
}
pub struct Scope<'a> {
    pub region: &'a str,
    pub account: &'a str,
    pub now: &'a str,
}

pub fn create(
    tx: &Transaction<'_>,
    scope: &Scope<'_>,
    input: &Value,
    allow: impl Fn(&str, &str) -> bool,
    read: impl FnOnce(&str, &str) -> Result<Source>,
) -> Result<Value> {
    let Scope {
        region,
        account,
        now,
    } = *scope;
    let dataset = input["DatasetArn"].as_str().ok_or(Fault::InvalidInput)?;
    let name = input["DatasetImportJobName"]
        .as_str()
        .ok_or(Fault::InvalidInput)?;
    let prefix = format!("arn:aws:forecast:{region}:{account}:");
    let Some(parent) = dataset
        .strip_prefix(&format!("{prefix}dataset/"))
        .filter(|s| !s.is_empty() && !s.contains('/'))
    else {
        return Err(
            if allow(
                "forecast:CreateDatasetImportJob",
                &format!("{prefix}dataset-import-job/*"),
            ) {
                Fault::NotFound
            } else {
                Fault::Denied
            },
        );
    };
    let arn = format!("{prefix}dataset-import-job/{parent}/{name}");
    let config = &input["DataSource"]["S3Config"];
    let role = config["RoleArn"].as_str().ok_or(Fault::InvalidInput)?;
    let path = config["Path"].as_str().ok_or(Fault::InvalidInput)?;
    if config.get("KMSKeyArn").is_some()
        || input.get("TimeZone").is_some()
        || input.get("GeolocationFormat").is_some()
        || input["UseGeolocationForTimeZone"] == true
        || input.get("Format").is_some_and(|v| v != "CSV")
        || !path
            .strip_prefix("s3://")
            .and_then(|s| s.split_once('/'))
            .is_some_and(|(bucket, key)| {
                (3..=63).contains(&bucket.len())
                    && !key.is_empty()
                    && !key.ends_with('/')
                    && bucket.bytes().all(|b| {
                        b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'.' || b == b'-'
                    })
                    && !bucket.starts_with(['.', '-'])
                    && !bucket.ends_with(['.', '-'])
            })
    {
        return Err(Fault::InvalidInput);
    }
    let mut tags = BTreeMap::new();
    if let Some(items) = input.get("Tags") {
        for item in items.as_array().ok_or(Fault::InvalidInput)? {
            tags.insert(
                item["Key"].as_str().ok_or(Fault::InvalidInput)?,
                item["Value"].as_str().ok_or(Fault::InvalidInput)?,
            );
        }
    }
    if tags.len() > 50 {
        return Err(Fault::Limit);
    }
    if !allow("forecast:CreateDatasetImportJob", &arn)
        || !allow("iam:PassRole", role)
        || (!tags.is_empty() && !allow("forecast:TagResource", &arn))
    {
        return Err(Fault::Denied);
    }
    if !role.starts_with(&format!("arn:aws:iam::{account}:role/")) {
        return Err(Fault::InvalidInput);
    }
    let doc = document(tx, region, "dataset", dataset)?;
    let format = input["TimestampFormat"].as_str().unwrap_or("");
    let mode = input["ImportMode"].as_str().unwrap_or("FULL");
    if !matches!(mode, "FULL" | "INCREMENTAL")
        || !matches!(format, "" | "yyyy-MM-dd" | "yyyy-MM-dd HH:mm:ss")
        || format == "yyyy-MM-dd"
            && doc["DataFrequency"]
                .as_str()
                .is_some_and(|s| !s.is_empty() && !s.ends_with(['Y', 'M', 'W', 'D']))
    {
        return Err(Fault::InvalidInput);
    }
    let (jobs,taken):(i64,bool)=tx.query_row("SELECT count(*),coalesce(max(parent=? AND name=?),0) FROM aws_catalog_resources WHERE service='forecast' AND region=? AND kind='datasetImportJob'",[parent,name,region],|r|Ok((r.get(0)?,r.get(1)?)))?;
    if taken {
        return Err(Fault::AlreadyExists);
    }
    if jobs >= 1000 {
        return Err(Fault::Limit);
    }
    let mut job = json!({"DatasetImportJobName":name,"DatasetImportJobArn":arn,"DatasetArn":dataset,"DataSource":input["DataSource"],"Format":"CSV","ImportMode":mode,"CreationTime":now,"LastModificationTime":now});
    if !format.is_empty() {
        job["TimestampFormat"] = json!(format)
    }
    let failure = match read(role, path)? {
        Source::Untrusted => Some(format!(
            "Amazon Forecast cannot assume the role {role}: it does not exist or does not trust forecast.amazonaws.com."
        )),
        Source::Denied => Some(format!(
            "The role {role} is not allowed s3:GetObject on {path}."
        )),
        Source::Bytes(data) if data.len() <= 1 << 20 => match statistics(&doc, format, &data) {
            Err(reason) => Some(reason),
            Ok((count, stats)) => {
                let size = save_import(
                    tx,
                    &doc,
                    &arn,
                    format,
                    mode == "INCREMENTAL",
                    &data,
                    (dataset, count),
                )?;
                if let Some(size) = size {
                    job["DataSize"] = json!(size);
                    job["FieldStatistics"] = stats;
                    None
                } else {
                    Some("The dataset would hold more than the simulator's bound of 8 MiB of imported target data.".into())
                }
            }
        },
        _ => Some(format!(
            "The object {path} does not exist or is larger than the simulator's 1 MiB import bound."
        )),
    };
    if let Some(reason) = failure {
        job["Status"] = json!("CREATE_FAILED");
        job["Message"] = json!(reason)
    } else {
        job["Status"] = json!("ACTIVE")
    }
    let text = serde_json::to_string(&job)?;
    if text.len() > 65536 {
        return Err(Fault::Limit);
    }
    let seq: i64 = tx.query_row(
        "SELECT next FROM aws_catalog_sequence WHERE id=1",
        [],
        |r| r.get(0),
    )?;
    if tx.execute(
        "UPDATE aws_catalog_sequence SET next=? WHERE id=1 AND next=?",
        params![seq.checked_add(1).ok_or(Fault::Storage)?,seq],
    )? != 1 || tx.execute(
        "INSERT INTO aws_catalog_resources VALUES('forecast',?,'datasetImportJob',?,?,?,?,?,?,?,1)",
        params![region,parent,name,name,arn,text,serde_json::to_string(&tags)?,seq],
    )? != 1 { return Err(Fault::Storage) }
    let total:i64=tx.query_row("SELECT (SELECT coalesce(sum(length(document)+length(tags)),0) FROM aws_catalog_resources)+(SELECT coalesce(sum(length(CAST(description AS BLOB))+200),0) FROM aws_ec2_prefix_list_entries)",[],|r|r.get(0))?;
    if total > 32 << 20 {
        return Err(Fault::Limit);
    }
    Ok(json!({"DatasetImportJobArn":arn}))
}
