//! Stored job metadata only. No job creation, document access or inference.
use super::{Attachment, Fields, Hook, Input, Lookup, Projection, Raw, Result, attach, page};
use crate::value::Canonical;
use serde_json::{Value, json};

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "comprehendmedical.DescribeEntitiesDetectionV2Job.check",
        Hook::Check(check),
    ),
    (
        "comprehendmedical.DescribeEntitiesDetectionV2Job.handle",
        Hook::Handle(jobs),
    ),
    (
        "comprehendmedical.ListEntitiesDetectionV2Jobs.check",
        Hook::Check(check),
    ),
    (
        "comprehendmedical.ListEntitiesDetectionV2Jobs.handle",
        Hook::Handle(jobs),
    ),
    (
        "comprehendmedical.DescribePHIDetectionJob.check",
        Hook::Check(check),
    ),
    (
        "comprehendmedical.DescribePHIDetectionJob.handle",
        Hook::Handle(jobs),
    ),
    (
        "comprehendmedical.ListPHIDetectionJobs.check",
        Hook::Check(check),
    ),
    (
        "comprehendmedical.ListPHIDetectionJobs.handle",
        Hook::Handle(jobs),
    ),
    (
        "comprehendmedical.DescribeICD10CMInferenceJob.check",
        Hook::Check(check),
    ),
    (
        "comprehendmedical.DescribeICD10CMInferenceJob.handle",
        Hook::Handle(jobs),
    ),
    (
        "comprehendmedical.ListICD10CMInferenceJobs.check",
        Hook::Check(check),
    ),
    (
        "comprehendmedical.ListICD10CMInferenceJobs.handle",
        Hook::Handle(jobs),
    ),
    (
        "comprehendmedical.DescribeRxNormInferenceJob.check",
        Hook::Check(check),
    ),
    (
        "comprehendmedical.DescribeRxNormInferenceJob.handle",
        Hook::Handle(jobs),
    ),
    (
        "comprehendmedical.ListRxNormInferenceJobs.check",
        Hook::Check(check),
    ),
    (
        "comprehendmedical.ListRxNormInferenceJobs.handle",
        Hook::Handle(jobs),
    ),
    (
        "comprehendmedical.DescribeSNOMEDCTInferenceJob.check",
        Hook::Check(check),
    ),
    (
        "comprehendmedical.DescribeSNOMEDCTInferenceJob.handle",
        Hook::Handle(jobs),
    ),
    (
        "comprehendmedical.ListSNOMEDCTInferenceJobs.check",
        Hook::Check(check),
    ),
    (
        "comprehendmedical.ListSNOMEDCTInferenceJobs.handle",
        Hook::Handle(jobs),
    ),
];

fn check(fields: &mut Fields) -> attach::Checked {
    if matches!(fields.get("Filter"),Some(Raw::Object(f)) if f.len()>1) {
        return Err(attach::fault(
            "validation",
            "ValidationException",
            "You can only set one filter at a time.",
        ));
    }
    Ok(())
}

fn job(row: &rusqlite::Row) -> rusqlite::Result<(i64, Value)> {
    let text = |name: &str| row.get::<_, String>(name);
    let mut result = json!({"JobId":text("job_id")?,"JobStatus":text("status")?,"Message":text("message")?,
 "SubmitTime":row.get::<_,i64>("submit_ms")? as f64/1000.,
 "InputDataConfig":{"S3Bucket":text("input_bucket")?},"OutputDataConfig":{"S3Bucket":text("output_bucket")?},
 "DataAccessRoleArn":text("role")?,"LanguageCode":text("language")?});
    for (column, key) in [
        ("name", "JobName"),
        ("model_version", "ModelVersion"),
        ("kms_key", "KMSKey"),
    ] {
        if let Some(v) = row.get::<_, Option<String>>(column)? {
            result[key] = Value::String(v);
        }
    }
    for (column, key) in [
        ("input_key", "InputDataConfig"),
        ("output_key", "OutputDataConfig"),
    ] {
        if let Some(v) = row.get::<_, Option<String>>(column)? {
            result[key]["S3Key"] = Value::String(v);
        }
    }
    if let Some(ms) = row.get::<_, Option<i64>>("end_ms")? {
        result["EndTime"] = json!(ms as f64 / 1000.);
    }
    if let Some(dir) = row.get::<_, Option<String>>("output_directory")? {
        result["ManifestFilePath"] = json!(format!(
            "s3://{}/{dir}manifest.json",
            text("output_bucket")?
        ));
        result["OutputDataConfig"]["S3Key"] = Value::String(dir);
    }
    Ok((row.get("seq")?, result))
}

fn jobs(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    q.auth.authorize("*")?;
    let call = q.call;
    let describe = call.name.starts_with("Describe");
    let kind = call
        .name
        .strip_prefix("Describe")
        .and_then(|s| s.strip_suffix("Job"))
        .or_else(|| {
            call.name
                .strip_prefix("List")
                .and_then(|s| s.strip_suffix("Jobs"))
        })
        .ok_or_else(attach::internal)?;
    let mut query = String::from(
        "SELECT seq,job_id,name,status,message,submit_ms,end_ms,input_bucket,input_key,output_bucket,output_key,role,kms_key,language,output_directory,model_version FROM aws_comprehendmedical_jobs WHERE region=? AND job_type=?",
    );
    let mut args: Vec<rusqlite::types::Value> =
        vec![call.region.clone().into(), kind.to_owned().into()];
    if describe {
        let id = attach::text(q.input, "JobId");
        query.push_str(" AND job_id=?");
        args.push(id.to_owned().into());
        let (_, item) = match q
            .db
            .query_row(&query, rusqlite::params_from_iter(args), job)
        {
            Err(rusqlite::Error::QueryReturnedNoRows) => {
                return Err(attach::fault(
                    "notfound",
                    "ResourceNotFoundException",
                    format!("Job {id} was not found."),
                )
                .into());
            }
            r => r?,
        };
        return attach::reply(q, &json!({"ComprehendMedicalAsyncJobProperties":item}));
    }
    let mut scope = String::new();
    let mut desc = false;
    if let Some(Canonical::Object(filter)) = input.get("Filter") {
        for (field, value) in filter {
            match (field.as_str(), value) {
                ("JobName" | "JobStatus", Canonical::String(s)) => {
                    let column = if field == "JobName" { "name" } else { "status" };
                    scope = format!("{column}\0{s}");
                    query.push_str(&format!(" AND {column}=?"));
                    args.push(s.clone().into());
                }
                ("SubmitTimeBefore" | "SubmitTimeAfter", Canonical::Timestamp(t)) => {
                    let ms = t.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
                    desc = field == "SubmitTimeAfter";
                    scope = format!("{}\0{ms}", if desc { "after" } else { "before" });
                    query.push_str(if desc {
                        " AND submit_ms>?"
                    } else {
                        " AND submit_ms<?"
                    });
                    args.push(ms.into());
                }
                _ => return Err(attach::internal().into()),
            }
        }
    }
    if let Some(Raw::String(token)) = q.input.get("NextToken") {
        let after = page::page_after(token, call.name, &call.region, &scope).ok_or_else(|| {
            attach::fault(
                "validation",
                "InvalidRequestException",
                "The NextToken is not valid for this operation, Region and filter.",
            )
        })?;
        query.push_str(if desc { " AND seq<?" } else { " AND seq>?" });
        args.push(after.into());
    }
    let limit = match input.get("MaxResults") {
        Some(Canonical::Integer(n)) => *n,
        _ => 100,
    };
    query.push_str(if desc {
        " ORDER BY seq DESC LIMIT ?"
    } else {
        " ORDER BY seq ASC LIMIT ?"
    });
    args.push((limit + 1).into());
    let mut stmt = q.db.prepare(&query)?;
    let mut items = Vec::new();
    let mut out = json!({});
    let mut last = 0;
    for row in stmt.query_map(rusqlite::params_from_iter(args), job)? {
        let (seq, value) = row?;
        if items.len() as i64 == limit {
            out["NextToken"] = json!(page::page_token(call.name, &call.region, &scope, last));
            break;
        }
        items.push(value);
        last = seq;
    }
    out["ComprehendMedicalAsyncJobPropertiesList"] = Value::Array(items);
    attach::reply(q, &out)
}
