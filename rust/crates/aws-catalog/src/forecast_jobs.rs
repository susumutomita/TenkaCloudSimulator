//! CreateDatasetImportJob after official shape, path, role ARN, reserved tag
//! and supported-option validation. Abort the entire transaction on Err.
//! Only service-level import failures commit a CREATE_FAILED job.
use super::{Fault, Result, document, fields, save_import, statistics::Column};
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;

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
                if super::timestamp(&s, format).is_none() {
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
            let key = item["Key"].as_str().ok_or(Fault::InvalidInput)?;
            if key.get(..4).is_some_and(|s| s.eq_ignore_ascii_case("aws:")) {
                return Err(Fault::InvalidInput);
            }
            tags.insert(key, item["Value"].as_str().ok_or(Fault::InvalidInput)?);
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

/// Read an authorized job. The catalog projects the document onto the official
/// DescribeDatasetImportJob response shape before sending it.
pub fn describe(
    tx: &Transaction<'_>,
    region: &str,
    arn: &str,
    allow: impl FnOnce(&str, &str) -> bool,
) -> Result<Value> {
    if !allow("forecast:DescribeDatasetImportJob", arn) {
        return Err(Fault::Denied);
    }
    document(tx, region, "datasetImportJob", arn)
}

/// Imported objects belong to the dataset and survive deleting the job.
pub fn delete(
    tx: &Transaction<'_>,
    region: &str,
    arn: &str,
    allow: impl FnOnce(&str, &str) -> bool,
) -> Result<Value> {
    use rusqlite::OptionalExtension;
    if !allow("forecast:DeleteDatasetImportJob", arn) {
        return Err(Fault::Denied);
    }
    let (seq, generation): (i64, i64) = tx
        .query_row(
            "SELECT seq,generation FROM aws_catalog_resources
         WHERE service='forecast' AND region=? AND kind='datasetImportJob' AND arn=?",
            [region, arn],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .optional()?
        .ok_or(Fault::NotFound)?;
    if tx.execute(
        "DELETE FROM aws_catalog_resources WHERE service='forecast' AND region=?
         AND kind='datasetImportJob' AND arn=? AND seq=? AND generation=?",
        params![region, arn, seq, generation],
    )? != 1
    {
        return Err(Fault::Storage);
    }
    Ok(json!({}))
}

/// The three Forecast list operations share filtering and cursor semantics.
/// The catalog supplies pageDigest(operation, region, fingerprint(scope))
/// and projects the resulting documents onto the official summary shape.
pub fn list(
    tx: &Transaction<'_>,
    region: &str,
    operation: &str,
    input: &Value,
    allow: impl FnOnce(&str, &str) -> bool,
    page_digest: impl FnOnce(&str, &str, &Value) -> String,
) -> Result<Value> {
    let (kind, member, keys): (_, _, &[&str]) = match operation {
        "ListDatasetImportJobs" => (
            "datasetImportJob",
            "DatasetImportJobs",
            &["DatasetArn", "Status"],
        ),
        "ListPredictors" => ("predictor", "Predictors", &["DatasetGroupArn", "Status"]),
        "ListForecasts" => (
            "forecast",
            "Forecasts",
            &["DatasetGroupArn", "PredictorArn", "Status"],
        ),
        _ => return Err(Fault::InvalidInput),
    };
    let mut filters = Vec::new();
    for filter in input["Filters"].as_array().into_iter().flatten() {
        let key = filter["Key"].as_str().ok_or(Fault::InvalidInput)?;
        let value = filter["Value"].as_str().ok_or(Fault::InvalidInput)?;
        if !keys.contains(&key)
            || key == "Status"
                && !matches!(
                    value,
                    "ACTIVE"
                        | "CREATE_PENDING"
                        | "CREATE_IN_PROGRESS"
                        | "CREATE_FAILED"
                        | "DELETE_PENDING"
                        | "DELETE_IN_PROGRESS"
                        | "DELETE_FAILED"
                        | "CREATE_STOPPING"
                        | "CREATE_STOPPED"
                )
        {
            return Err(Fault::InvalidInput);
        }
        let equal = match filter["Condition"].as_str() {
            Some("IS") => true,
            Some("IS_NOT") => false,
            _ => return Err(Fault::InvalidInput),
        };
        filters.push((key, value, equal));
    }
    if !allow(&format!("forecast:{operation}"), "*") {
        return Err(Fault::Denied);
    }
    let limit = input["MaxResults"].as_u64().unwrap_or(100);
    let scope = match input.get("Filters") {
        None => json!({"Filters":[]}),
        Some(f) => json!({"Filters": f}),
    };
    let digest = page_digest(operation, region, &scope);
    let after = if let Some(token) = input.get("NextToken") {
        let suffix = token
            .as_str()
            .and_then(|t| t.strip_prefix(&digest))
            .ok_or(Fault::InvalidNextToken)?;
        let seq = i64::from_str_radix(suffix, 16).map_err(|_| Fault::InvalidNextToken)?;
        if seq < 0 || format!("{seq:016x}") != suffix {
            return Err(Fault::InvalidNextToken);
        }
        seq
    } else {
        0
    };
    let mut stmt = tx.prepare(
        "SELECT seq,document FROM aws_catalog_resources
         WHERE service='forecast' AND region=? AND kind=? AND seq>? ORDER BY seq",
    )?;
    let mut rows = stmt.query(params![region, kind, after])?;
    let mut docs = Vec::new();
    let mut last = after;
    let mut result = json!({});
    while let Some(row) = rows.next()? {
        let doc: Value = serde_json::from_str(&row.get::<_, String>(1)?)?;
        if !filters
            .iter()
            .all(|&(key, value, equal)| (doc[key] == value) == equal)
        {
            continue;
        }
        if docs.len() as u64 == limit {
            result["NextToken"] = json!(format!("{digest}{last:016x}"));
            break;
        }
        last = row.get(0)?;
        docs.push(doc);
    }
    result[member] = Value::Array(docs);
    Ok(result)
}

#[test]
fn filtered_pages_continue_from_the_last_match_and_deletion_keeps_imports() {
    let mut db = rusqlite::Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    let tx = db.transaction().unwrap();
    for (seq, kind, arn, status) in [
        (1, "dataset", "sales", "ACTIVE"),
        (2, "datasetImportJob", "first", "ACTIVE"),
        (3, "datasetImportJob", "failed", "CREATE_FAILED"),
        (4, "datasetImportJob", "second", "ACTIVE"),
        (5, "predictor", "trained", "ACTIVE"),
        (6, "forecast", "generated", "ACTIVE"),
    ] {
        let doc = json!({"Status":status,"DatasetArn":"sales","Name":arn});
        tx.execute(
            "INSERT INTO aws_catalog_resources VALUES('forecast','us-east-1',?,'',?,?,?,?, '{}',?,1)",
            params![kind,arn,arn,arn,doc.to_string(),seq],
        ).unwrap();
    }
    tx.execute("INSERT INTO aws_forecast_objects(dataset,job,format,data) VALUES('sales','first','csv',X'01')",[]).unwrap();
    let page = |op, input: &Value| {
        list(
            &tx,
            "us-east-1",
            op,
            input,
            |_, arn| arn == "*",
            |_, _, scope| {
                assert!(scope["Filters"].is_array());
                "0123456789abcdef".into()
            },
        )
    };
    let mut request = json!({"MaxResults":1,"Filters":[{"Key":"Status","Value":"CREATE_FAILED","Condition":"IS_NOT"}]});
    let first = page("ListDatasetImportJobs", &request).unwrap();
    assert_eq!(first["DatasetImportJobs"][0]["Name"], "first");
    assert_eq!(first["NextToken"], "0123456789abcdef0000000000000002");
    request["NextToken"] = first["NextToken"].clone();
    let second = page("ListDatasetImportJobs", &request).unwrap();
    assert_eq!(second["DatasetImportJobs"][0]["Name"], "second");
    assert!(second.get("NextToken").is_none());
    request["NextToken"] = json!("invalid");
    assert_eq!(
        page("ListDatasetImportJobs", &request),
        Err(Fault::InvalidNextToken)
    );
    assert_eq!(
        page("ListPredictors", &json!({})).unwrap()["Predictors"][0]["Name"],
        "trained"
    );
    assert_eq!(
        page("ListForecasts", &json!({})).unwrap()["Forecasts"][0]["Name"],
        "generated"
    );
    assert_eq!(
        delete(&tx, "us-east-1", "first", |_, _| false),
        Err(Fault::Denied)
    );
    assert_eq!(
        describe(&tx, "us-east-1", "first", |_, _| true).unwrap()["Status"],
        "ACTIVE"
    );
    assert_eq!(
        delete(&tx, "us-west-1", "first", |_, _| true),
        Err(Fault::NotFound)
    );
    delete(&tx, "us-east-1", "first", |_, _| true).unwrap();
    assert_eq!(
        describe(&tx, "us-east-1", "first", |_, _| true),
        Err(Fault::NotFound)
    );
    assert_eq!(
        tx.query_row(
            "SELECT count(*) FROM aws_forecast_objects WHERE job='first'",
            [],
            |r| r.get::<_, i64>(0)
        )
        .unwrap(),
        1
    );
}
