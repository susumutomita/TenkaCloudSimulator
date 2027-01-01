//! Dataset import jobs. An error aborts the transaction of the request; what
//! the data or the role causes is stored as a job that failed.
use super::{
    Fault, Result, document, input, invalid, limit, missing,
    statistics::Column,
    training::{fields, save_import, timestamp},
};
use rusqlite::Transaction;
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach,
    store::{Row, read, write},
};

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
                if timestamp(&s, format).is_none() {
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

/// What the role of the import reads.
pub(super) enum Source {
    Untrusted,
    Denied,
    Missing,
    Bytes(Vec<u8>),
}
pub(super) struct Scope<'a> {
    pub(super) region: &'a str,
    pub(super) account: &'a str,
    pub(super) now: &'a str,
}

pub(super) fn create(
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
    input::import(input)?;
    let text = |value: &Value| value.as_str().unwrap_or_default().to_owned();
    let dataset = &*text(&input["DatasetArn"]);
    let name = &*text(&input["DatasetImportJobName"]);
    let prefix = format!("arn:aws:forecast:{region}:{account}:");
    let Some(parent) = dataset
        .strip_prefix(&format!("{prefix}dataset/"))
        .filter(|s| !s.is_empty() && !s.contains('/'))
    else {
        if !allow(
            "forecast:CreateDatasetImportJob",
            &format!("{prefix}dataset-import-job/*"),
        ) {
            return Err(Fault::Denied);
        }
        return Err(missing(format!("The dataset {dataset} does not exist.")));
    };
    let arn = format!("{prefix}dataset-import-job/{parent}/{name}");
    let config = &input["DataSource"]["S3Config"];
    let (role, path) = (&*text(&config["RoleArn"]), &*text(&config["Path"]));
    let tags = input::tags(input)?;
    if !allow("forecast:CreateDatasetImportJob", &arn)
        || !allow("iam:PassRole", role)
        || (!tags.is_empty() && !allow("forecast:TagResource", &arn))
    {
        return Err(Fault::Denied);
    }
    if input::role_account(role) != Some(account) {
        return Err(invalid("Passing a role across accounts is not allowed."));
    }
    let doc = document(tx, region, "dataset", dataset)?;
    let format = input["TimestampFormat"].as_str().unwrap_or("");
    let mode = input["ImportMode"].as_str().unwrap_or("FULL");
    if format == "yyyy-MM-dd"
        && doc["DataFrequency"]
            .as_str()
            .is_some_and(|s| !s.is_empty() && !s.ends_with(['Y', 'M', 'W', 'D']))
    {
        return Err(invalid(
            "TimestampFormat yyyy-MM-dd is supported only for the Y, M, W and D data frequencies.",
        ));
    }
    let (jobs,taken):(i64,bool)=tx.query_row("SELECT count(*),coalesce(max(parent=? AND name=?),0) FROM aws_catalog_resources WHERE service='forecast' AND region=? AND kind='datasetImportJob'",[parent,name,region],|r|Ok((r.get(0)?,r.get(1)?)))?;
    if taken {
        return Err(Fault::Refused(
            "ResourceAlreadyExistsException",
            format!("A dataset import job named {name} already exists for this dataset."),
        ));
    }
    if jobs >= 1000 {
        return Err(limit("A Region holds at most 1000 dataset import jobs."));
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
    let row = Row {
        service: "forecast".into(),
        region: region.into(),
        kind: "datasetImportJob".into(),
        parent: parent.into(),
        id: name.into(),
        name: name.into(),
        arn: arn.clone(),
        document: attach::document(&job).map_err(|_| Fault::Storage)?,
        tags: tags
            .into_iter()
            .map(|(key, value)| (key.into(), value.into()))
            .collect(),
        seq: write::next_seq(tx)?,
        ..Row::default()
    };
    write::insert_row(tx, &row)?;
    Ok(json!({"DatasetImportJobArn": arn}))
}

/// Imported objects belong to the dataset and survive deleting the job.
pub(super) fn delete(
    tx: &Transaction<'_>,
    region: &str,
    arn: &str,
    allow: impl FnOnce(&str, &str) -> bool,
) -> Result<Value> {
    if !allow("forecast:DeleteDatasetImportJob", arn) {
        return Err(Fault::Denied);
    }
    document(tx, region, "datasetImportJob", arn)?;
    write::delete_row(tx, &read::find_arn(tx, "forecast", arn)?)?;
    Ok(Value::Null)
}
