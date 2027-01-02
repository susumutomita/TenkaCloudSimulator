//! Regional inventory of stored Managed Service for Apache Flink applications.
use crate::{
    attach::{self, Attachment, Hook, Input},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{self, page},
    value::{Canonical, project},
};

use crate::attach::text;
use crate::inventory::timestamp;
use rusqlite::OptionalExtension;
use serde_json::{Value, json};
use std::collections::BTreeMap;
pub(crate) const HOOKS: &[Attachment] = &[
    (
        "kinesisanalyticsv2.CreateApplicationSnapshot.handle",
        Hook::Handle(metadata),
    ),
    (
        "kinesisanalyticsv2.ListApplicationSnapshots.handle",
        Hook::Handle(metadata),
    ),
    (
        "kinesisanalyticsv2.DescribeApplicationSnapshot.handle",
        Hook::Handle(metadata),
    ),
    (
        "kinesisanalyticsv2.DeleteApplicationSnapshot.handle",
        Hook::Handle(metadata),
    ),
    (
        "kinesisanalyticsv2.UpdateApplication.check",
        Hook::Check(runtime_request),
    ),
    (
        "kinesisanalyticsv2.UpdateApplication.handle",
        Hook::Handle(metadata),
    ),
    (
        "kinesisanalyticsv2.ListApplications.handle",
        Hook::Handle(list),
    ),
    (
        "kinesisanalyticsv2.DescribeApplication.handle",
        Hook::Handle(metadata),
    ),
    (
        "kinesisanalyticsv2.DescribeApplicationVersion.handle",
        Hook::Handle(metadata),
    ),
    (
        "kinesisanalyticsv2.ListApplicationVersions.handle",
        Hook::Handle(metadata),
    ),
    (
        "kinesisanalyticsv2.TagResource.handle",
        Hook::Handle(metadata),
    ),
    (
        "kinesisanalyticsv2.UntagResource.handle",
        Hook::Handle(metadata),
    ),
    (
        "kinesisanalyticsv2.ListTagsForResource.handle",
        Hook::Handle(metadata),
    ),
    (
        "kinesisanalyticsv2.DeleteApplication.handle",
        Hook::Handle(metadata),
    ),
    (
        "kinesisanalyticsv2.ListApplicationOperations.handle",
        Hook::Handle(metadata),
    ),
    (
        "kinesisanalyticsv2.DescribeApplicationOperation.handle",
        Hook::Handle(metadata),
    ),
];

fn list(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let call = q.call;
    let limit = match input.get("Limit") {
        Some(Canonical::Integer(n @ 1..=50)) => *n,
        None => 50,
        _ => {
            return Err(
                attach::fault("validation", "InvalidArgumentException", "Invalid Limit.").into(),
            );
        }
    };
    let after = match input.get("NextToken") {
        None => 0,
        Some(Canonical::String(token)) => page::page_after(token, call.name, &call.region, "")
            .ok_or_else(|| {
                attach::fault(
                    "token",
                    "InvalidArgumentException",
                    "The NextToken is not valid for this request.",
                )
            })?,
        _ => return Err(store::Error::Invalid("invalid application token type").into()),
    };
    q.auth.authorize("*")?;
    let mut statement = q.db.prepare(
        "SELECT arn,name,runtime,mode,version,seq FROM aws_flink_applications
         WHERE region=? AND seq>? ORDER BY seq LIMIT ?",
    )?;
    let mut rows = statement.query(rusqlite::params![call.region, after, limit + 1])?;
    let mut summaries = Vec::new();
    let mut fields = Fields::new();
    let mut last = 0;
    while let Some(row) = rows.next()? {
        if summaries.len() == limit as usize {
            fields.insert(
                "NextToken".into(),
                Raw::String(page::page_token(call.name, &call.region, "", last)),
            );
            break;
        }
        // The Go catalog stores application definitions only. Its summaries
        // always report READY, independent of any execution environment.
        let mut summary = Fields::from([
            ("ApplicationARN".into(), Raw::String(row.get(0)?)),
            ("ApplicationName".into(), Raw::String(row.get(1)?)),
            ("RuntimeEnvironment".into(), Raw::String(row.get(2)?)),
            (
                "ApplicationVersionId".into(),
                Raw::Number(row.get::<_, i64>(4)?.to_string()),
            ),
            ("ApplicationStatus".into(), Raw::String("READY".into())),
        ]);
        if let Some(mode) = row.get::<_, Option<String>>(3)? {
            summary.insert("ApplicationMode".into(), Raw::String(mode));
        }
        last = row.get(5)?;
        summaries.push(Raw::Object(summary));
    }
    fields.insert("ApplicationSummaries".into(), Raw::Array(summaries));
    let model = call.service.model();
    let shape = model.operations[call.name]
        .output
        .as_deref()
        .ok_or(store::Error::Invalid("missing application list shape"))?;
    match project(model, shape, &Raw::Object(fields), 0) {
        Some(Raw::Object(output)) => Ok(output),
        _ => Err(store::Error::Invalid("invalid application summaries").into()),
    }
}

fn missing(message: String) -> crate::value::Failure {
    attach::fault("notfound", "ResourceNotFoundException", message)
}

fn metadata(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let op = q.call.name;
    let region = &q.call.region;
    let name = text(q.input, "ApplicationName");
    let tags = matches!(op, "TagResource" | "UntagResource" | "ListTagsForResource");
    let arn = if tags {
        let value = text(q.input, "ResourceARN");
        static ARN: std::sync::LazyLock<regex::Regex> = std::sync::LazyLock::new(|| {
            regex::Regex::new(r"^arn:aws:kinesisanalytics:[a-z0-9-]+:[0-9]{12}:(application|snapshot)/[a-zA-Z0-9_.-]+$").unwrap()
        });
        if !ARN.is_match(value) {
            return Err(attach::fault("validation","InvalidArgumentException", "ResourceARN must be an application ARN of the form arn:aws:kinesisanalytics:<region>:<account>:application/<name>.").into());
        }
        value.to_owned()
    } else {
        format!(
            "arn:aws:kinesisanalytics:{region}:{}:application/{name}",
            q.env.account
        )
    };
    let mut added = BTreeMap::new();
    if let Some(Raw::Array(items)) = q.input.get("Tags") {
        for item in items {
            let Raw::Object(tag) = item else {
                return Err(attach::internal().into());
            };
            added.insert(text(tag, "Key").into(), text(tag, "Value").into());
        }
    }
    check_count(added.len())?;
    q.auth.authorize(&arn)?;
    if tags && arn.contains(":snapshot/") {
        return Err(missing(format!("Resource {arn} was not found.")).into());
    }
    let db = crate::mutation::begin(q.call.request, q.db)?;
    let (runtime, current, created, labels, description, mode) = db
        .query_row(
            "SELECT runtime,version,created_ms,tags,description,mode
         FROM aws_flink_applications WHERE arn=? AND region=?",
            rusqlite::params![arn, region],
            |r| {
                Ok((
                    r.get::<_, String>(0)?,
                    r.get::<_, i64>(1)?,
                    r.get::<_, i64>(2)?,
                    r.get::<_, String>(3)?,
                    r.get::<_, Option<String>>(4)?,
                    r.get::<_, Option<String>>(5)?,
                ))
            },
        )
        .optional()?
        .ok_or_else(|| {
            let message = format!("Application {arn} was not found.");
            if op == "ListApplicationSnapshots" {
                attach::fault("validation", "InvalidArgumentException", message)
            } else {
                missing(message)
            }
        })?;
    let mut labels: BTreeMap<String, String> =
        serde_json::from_str(&labels).map_err(|_| attach::internal())?;
    let version = |id: i64| {
        db.query_row(
            "SELECT role,created_ms,runtime,code FROM aws_flink_versions WHERE arn=? AND version=?",
            rusqlite::params![arn, id],
            |r| {
                Ok((
                    r.get::<_, String>(0)?,
                    r.get::<_, i64>(1)?,
                    r.get::<_, Option<String>>(2)?,
                    r.get::<_, Option<String>>(3)?,
                ))
            },
        )
        .optional()
    };
    let active = version(current)?.ok_or_else(attach::internal)?;
    if active.2.as_ref().is_some_and(|v| v != &runtime) {
        return Err(attach::internal().into());
    }
    let active_code = code_description(active.3.as_deref())?;
    let out = match op {
        "ListTagsForResource" => {
            json!({"Tags":labels.iter().map(|(k,v)|json!({"Key":k,"Value":v})).collect::<Vec<_>>()})
        }
        "TagResource" | "UntagResource" => {
            labels.extend(added);
            if let Some(Raw::Array(keys)) = q.input.get("TagKeys") {
                for key in keys {
                    let Raw::String(key) = key else {
                        return Err(attach::internal().into());
                    };
                    labels.remove(key);
                }
            }
            check_count(labels.len())?;
            store::write::exactly_one(db.execute(
                "UPDATE aws_flink_applications SET tags=? WHERE arn=?",
                rusqlite::params![json!(labels).to_string(), arn],
            ))?;
            json!({})
        }
        "DeleteApplication" => {
            if !matches!(input.get("CreateTimestamp"),Some(Canonical::Timestamp(t)) if t.unix_timestamp()==created/1000)
            {
                return Err(attach::fault("stale", "ConcurrentModificationException", "CreateTimestamp does not match the application; read it with DescribeApplication.").into());
            }
            store::write::exactly_one(
                db.execute("DELETE FROM aws_flink_applications WHERE arn=?", [&arn]),
            )?;
            json!({})
        }
        _ if runtime.starts_with("SQL-")
            && !matches!(op, "DescribeApplication" | "UpdateApplication") =>
        {
            let message = format!(
                "{op} is supported only for Managed Service for Apache Flink, not for the SQL runtime {runtime}."
            );
            return Err(
                attach::fault("unsupported", "UnsupportedOperationException", message).into(),
            );
        }
        // The stored application is always READY. There is no job state
        // to capture. Match the modeled outcomes without creating a record.
        "CreateApplicationSnapshot" => {
            return Err(attach::fault(
                "validation",
                "InvalidApplicationConfigurationException",
                format!(
                    "A snapshot is taken of a RUNNING application; application {name} is READY."
                ),
            )
            .into());
        }
        "DescribeApplicationSnapshot" | "DeleteApplicationSnapshot" => {
            let snapshot = text(q.input, "SnapshotName");
            return Err(missing(format!(
                "Snapshot {snapshot} of application {name} was not found."
            ))
            .into());
        }
        "ListApplicationSnapshots" => {
            if let Some(Canonical::String(token)) = input.get("NextToken")
                && page::page_after(token, q.call.name, region, name).is_none()
            {
                return Err(attach::fault(
                    "token",
                    "InvalidArgumentException",
                    "The NextToken is not valid for this request.",
                )
                .into());
            }
            json!({"SnapshotSummaries":[]})
        }
        "DescribeApplication" | "DescribeApplicationVersion" | "UpdateApplication" => {
            let (field, id, record) =
                if let Some(Canonical::Integer(id)) = input.get("ApplicationVersionId") {
                    let old = version(*id)?.ok_or_else(|| {
                        missing(format!("Version {id} of application {name} was not found."))
                    })?;
                    ("ApplicationVersionDetail", *id, old)
                } else if op == "UpdateApplication" {
                    let next = update_runtime(q, input, &db, &arn, current, &runtime)?;
                    (
                        "ApplicationDetail",
                        next,
                        version(next)?.ok_or_else(attach::internal)?,
                    )
                } else {
                    ("ApplicationDetail", current, active)
                };
            let (role, ms, stored, code) = record;
            let mut detail = json!({
               "ApplicationARN":arn, "ApplicationName":name,
               "RuntimeEnvironment":stored.unwrap_or(runtime),
               "ServiceExecutionRole":role,"ApplicationStatus":"READY",
               "ApplicationVersionId":id,"CreateTimestamp":timestamp(created)?,
               "LastUpdateTimestamp":timestamp(ms)?,
               "ApplicationVersionCreateTimestamp":timestamp(ms)?
            });
            if let Some(v) = description {
                detail["ApplicationDescription"] = json!(v)
            }
            if let Some(v) = mode {
                detail["ApplicationMode"] = json!(v)
            }
            if id > 1 {
                detail["ApplicationVersionUpdatedFrom"] = json!(id - 1)
            }
            let definition = if id == current {
                active_code
            } else {
                code_description(code.as_deref())?
            };
            if let Some(c) = definition {
                detail["ApplicationConfigurationDescription"] = c;
            }
            json!({(field):detail})
        }
        "DescribeApplicationOperation" => {
            let id = text(q.input, "OperationId");
            let (ms, reason) = db
                .query_row(
                    "SELECT at_ms,reason FROM aws_flink_failed_starts WHERE arn=? AND id=?",
                    [&arn, id],
                    |r| Ok((r.get(0)?, r.get::<_, String>(1)?)),
                )
                .optional()?
                .ok_or_else(|| {
                    missing(format!(
                        "Operation {id} of application {name} was not found."
                    ))
                })?;
            let mut item = failed(ms)?;
            item["OperationFailureDetails"] = json!({"ErrorInfo":{"ErrorString":reason}});
            json!({"ApplicationOperationInfoDetails":item})
        }
        "ListApplicationOperations" | "ListApplicationVersions" => {
            history(q, input, &db, &arn, name)?
        }
        _ => return Err(attach::internal().into()),
    };
    let result = attach::reply(q, &out)?;
    crate::mutation::commit(q.call.request, db)?;
    Ok(result)
}

fn failed(ms: i64) -> Result<Value> {
    let at = timestamp(ms)?;
    Ok(
        json!({"Operation":"StartApplication","OperationStatus":"FAILED","StartTime":at,"EndTime":at}),
    )
}
fn history(
    q: &Lookup,
    input: &Input,
    db: &rusqlite::Connection,
    arn: &str,
    name: &str,
) -> Result<Value> {
    let call = q.call;
    let versions = call.name == "ListApplicationVersions";
    let operation = match text(q.input, "Operation") {
        "" => "StartApplication",
        v => v,
    };
    let status = match text(q.input, "OperationStatus") {
        "" => "FAILED",
        v => v,
    };
    let scope = if versions {
        name.to_owned()
    } else {
        format!("{name}\0{operation}\0{status}")
    };
    let limit = match input.get("Limit") {
        Some(Canonical::Integer(n)) => *n,
        _ => 50,
    };
    let cursor = match input.get("NextToken") {
        Some(Canonical::String(t)) => page::page_after(t, call.name, &call.region, &scope)
            .ok_or_else(|| {
                attach::fault(
                    "token",
                    "InvalidArgumentException",
                    "The NextToken is not valid for this request.",
                )
            })?,
        _ if versions => 0,
        _ => i64::MAX,
    };
    let mut items = Vec::new();
    let mut out = json!({});
    if versions || operation == "StartApplication" && status == "FAILED" {
        let sql = if versions {
            "SELECT version FROM aws_flink_versions WHERE arn=? AND version>? ORDER BY version LIMIT ?"
        } else {
            "SELECT seq,id,at_ms FROM aws_flink_failed_starts WHERE arn=? AND seq<? ORDER BY seq DESC LIMIT ?"
        };
        let mut stmt = db.prepare(sql)?;
        let mut rows = stmt.query(rusqlite::params![arn, cursor, limit + 1])?;
        let mut last = 0;
        while let Some(row) = rows.next()? {
            if items.len() == limit as usize {
                out["NextToken"] = json!(page::page_token(call.name, &call.region, &scope, last));
                break;
            }
            last = row.get(0)?;
            items.push(if versions {
                json!({"ApplicationVersionId":last,"ApplicationStatus":"READY"})
            } else {
                let mut item = failed(row.get(2)?)?;
                item["OperationId"] = json!(row.get::<_, String>(1)?);
                item
            });
        }
    }
    out[if versions {
        "ApplicationVersionSummaries"
    } else {
        "ApplicationOperationInfoList"
    }] = Value::Array(items);
    Ok(out)
}

fn check_count(count: usize) -> Result<()> {
    if count > 50 {
        return Err(attach::fault(
            "tags",
            "TooManyTagsException",
            "An application holds at most 50 user-defined tags.",
        )
        .into());
    }
    Ok(())
}

// Inspect only stored metadata. Never read the referenced object.
fn code_description(raw: Option<&str>) -> Result<Option<Value>> {
    let Some(raw) = raw else { return Ok(None) };
    let code: Value = serde_json::from_str(raw).map_err(|_| attach::internal())?;
    let required = |key: &str| {
        code[key]
            .as_str()
            .filter(|s| !s.is_empty())
            .ok_or_else(attach::internal)
    };
    let bucket = required("bucket")?;
    let key = required("key")?;
    let mut location = json!({"BucketARN":format!("arn:aws:s3:::{bucket}"),"FileKey":key});
    if let Some(v) = code["version"].as_str().filter(|s| !s.is_empty()) {
        location["ObjectVersion"] = json!(v)
    }
    Ok(Some(json!({
      "ApplicationCodeConfigurationDescription":{
         "CodeContentType":"ZIPFILE",
         "CodeContentDescription":{
             "CodeMD5":code["md5"].as_str().unwrap_or_default(),
             "CodeSize":code["size"].as_i64().unwrap_or_default(),
             "S3ApplicationCodeLocationDescription":location
         }
      }
    })))
}

fn invalid_update(message: impl Into<String>) -> crate::value::Failure {
    attach::fault("validation", "InvalidArgumentException", message)
}

// A runtime version is a catalog setting. Never accept an execution role,
// code location or job configuration on this route.
fn runtime_request(fields: &mut Fields) -> attach::Checked {
    if fields.keys().any(|k| {
        !matches!(
            k.as_str(),
            "ApplicationName" | "CurrentApplicationVersionId" | "RuntimeEnvironmentUpdate"
        )
    }) {
        return Err(attach::fault(
            "unimplemented",
            "",
            "Only stored runtime version changes are supported.",
        ));
    }
    if !fields.contains_key("CurrentApplicationVersionId") {
        return Err(invalid_update(
            "CurrentApplicationVersionId is required: the simulator issues no ConditionalToken.",
        ));
    }
    Ok(())
}

fn update_runtime(
    q: &Lookup,
    input: &Input,
    tx: &rusqlite::Transaction,
    arn: &str,
    current: i64,
    runtime: &str,
) -> Result<i64> {
    let Some(Canonical::Integer(requested)) = input.get("CurrentApplicationVersionId") else {
        return Err(attach::internal().into());
    };
    if *requested != current {
        return Err(attach::fault("stale","ConcurrentModificationException",format!("CurrentApplicationVersionId {requested} is not the current version {current} of the application.")).into());
    }
    let next = match input.get("RuntimeEnvironmentUpdate") {
        Some(Canonical::String(to)) => to.as_str(),
        _ => runtime,
    };
    if runtime != next {
        if !runtime.starts_with("FLINK-") {
            return Err(invalid_update(format!("RuntimeEnvironmentUpdate is not supported for an application on {runtime}: in-place version upgrades are only for Apache Flink applications, not Studio or SQL applications.")).into());
        }
        if !next.starts_with("FLINK-") {
            return Err(invalid_update(format!("RuntimeEnvironmentUpdate {next} is not supported: an Apache Flink application can be upgraded only to another Apache Flink runtime.")).into());
        }
        if matches!(next, "FLINK-1_6" | "FLINK-1_8" | "FLINK-1_11") {
            return Err(invalid_update(format!("RuntimeEnvironmentUpdate {next} is not supported: AWS stopped creating applications for Apache Flink 1.6, 1.8 and 1.11 on 2024-11-05.")).into());
        }
    }
    if current >= 1000 {
        return Err(attach::fault(
            "limit",
            "LimitExceededException",
            "The simulator keeps at most 1000 versions per application.",
        )
        .into());
    }
    let now = i64::try_from(q.env.now.unix_timestamp_nanos().div_euclid(1_000_000))
        .map_err(|_| attach::internal())?;
    // Older rows inherited the then-current runtime. Freeze it before advancing.
    tx.execute(
        "UPDATE aws_flink_versions SET runtime=? WHERE arn=? AND runtime IS NULL",
        [runtime, arn],
    )?;
    store::write::exactly_one(tx.execute(
        "INSERT INTO aws_flink_versions(arn,version,role,created_ms,runtime,code)
 SELECT arn,version+1,role,?,?,code FROM aws_flink_versions WHERE arn=? AND version=?",
        rusqlite::params![now, next, arn, current],
    ))?;
    store::write::exactly_one(tx.execute(
        "UPDATE aws_flink_applications SET version=version+1,runtime=? WHERE arn=? AND version=?",
        rusqlite::params![next, arn, current],
    ))?;
    Ok(current + 1)
}
