//! Run a job. The objects, the assets and the state that records them commit
//! together. What the caller can correct becomes an error of the job.
use super::{
    ASSET_BYTES, ERROR_RESERVE, REVISION_ASSETS, arn, conflict, finalized,
    jobs::{Job, authorize},
    millis,
    request::{Kind, body},
    revision_path, room,
};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeSet;
use tenka_sim_aws_catalog::{
    attach::{Input, document, issue, platform, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{Raw, encode, json_object},
    references::{Error, Result},
    store::{read::find_arn, write::exactly_one},
    value::Failure,
};

/// What ends a job in its ERROR state.
type Problem = Option<Fields>;

fn problem(code: &str, message: impl Into<String>, more: Value) -> Result<Problem> {
    let mut fields = document(&more)?;
    fields.insert("Code".into(), Raw::String(code.into()));
    fields.insert("Message".into(), Raw::String(message.into()));
    Ok(Some(fields))
}

/// The errors of a job as they are stored. The optional echo of a long source
/// is dropped so that every error fits the reserve that the job was charged.
fn recorded(mut problem: Fields) -> Result<String> {
    for _ in 0..2 {
        let list = Raw::Array(vec![Raw::Object(problem.clone())]);
        let bytes = encode(&list).map_err(Failure::from)?;
        if bytes.len() <= ERROR_RESERVE {
            return String::from_utf8(bytes).map_err(|_| internal().into());
        }
        problem.remove("Details");
    }
    Err(internal().into())
}

fn object_arn(bucket: &str, key: &str) -> String {
    format!("arn:aws:s3:::{bucket}/{key}")
}

pub(super) fn start(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = authorize(q)?;
    let now = millis(q);
    let tx = mutation::begin(q.call.request, q.db)?;
    let job = Job::load(&tx, &q.call.region, &id, now)?;
    if job.state != "WAITING" {
        return Err(conflict(
            "JOB",
            &id,
            "Only a job in the WAITING state can be started.",
        ));
    }
    let kind = Kind::parse(&job.kind).ok_or_else(internal)?;
    let details = json_object(job.details.as_bytes()).map_err(|_| internal())?;
    let body = body(&details, kind).ok_or_else(internal)?;
    let entries = kind.entries(body);
    let problem = match kind {
        Kind::Import => import(q, &tx, &job, &entries, now)?,
        Kind::Export => export(q, &tx, &job, &entries)?,
    };
    let (state, errors) = match problem {
        None => ("COMPLETED", "[]".to_owned()),
        Some(problem) => ("ERROR", recorded(problem)?),
    };
    exactly_one(tx.execute(
        "UPDATE aws_dx_jobs SET state=?,errors=?,updated_ms=? WHERE id=? AND state='WAITING'",
        params![state, errors, now, id],
    ))?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

/// Copy the named objects into new assets. Every check and read comes before
/// the first insert, so a failed job stores no asset.
fn import(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    job: &Job,
    sources: &[&Fields],
    now: i64,
) -> Result<Problem> {
    let region = &q.call.region;
    let owner = json!({"ResourceType": "REVISION", "ResourceId": job.revision});
    if finalized(&find_arn(tx, super::SERVICE, &job.revision_arn)?) {
        return problem(
            "VALIDATION_EXCEPTION",
            "The revision was finalized before the job started.",
            owner,
        );
    }
    q.auth
        .action("dataexchange:CreateAsset", &job.revision_arn)?;
    let existing: i64 = tx.query_row(
        "SELECT count(*) FROM aws_dx_assets WHERE revision=?",
        [&job.revision_arn],
        |row| row.get(0),
    )?;
    if existing + sources.len() as i64 > REVISION_ASSETS {
        return problem(
            "SERVICE_QUOTA_EXCEEDED_EXCEPTION",
            format!("The simulator keeps at most {REVISION_ASSETS} assets per revision."),
            json!({
                "ResourceType": "REVISION", "ResourceId": job.revision,
                "LimitName": "Assets per revision", "LimitValue": REVISION_ASSETS,
            }),
        );
    }
    let mut objects = Vec::new();
    for source in sources {
        let (bucket, key) = (text(source, "Bucket"), text(source, "Key"));
        let place = json!({"ImportAssetsFromS3JobErrorDetails": [{"Bucket": bucket, "Key": key}]});
        let decision = q.auth.decide("s3:GetObject", &object_arn(bucket, key))?;
        if decision != "allowed" {
            return problem(
                "ACCESS_DENIED_EXCEPTION",
                format!("IAM evaluation of s3:GetObject: {decision}"),
                json!({"Details": place}),
            );
        }
        let Some(data) = platform(q).object(tx, region, bucket, key, i64::MAX)? else {
            return problem(
                "RESOURCE_NOT_FOUND_EXCEPTION",
                "The S3 object does not exist in this Region.",
                json!({"Details": place}),
            );
        };
        if data.len() > ASSET_BYTES {
            return problem(
                "SERVICE_QUOTA_EXCEEDED_EXCEPTION",
                format!("The simulator accepts assets of at most {ASSET_BYTES} bytes."),
                json!({
                    "Details": place, "LimitName": "Asset size in GB",
                    "LimitValue": ASSET_BYTES as f64 / (1u64 << 30) as f64,
                }),
            );
        }
        objects.push((key, data));
    }
    match room(tx, region, objects.iter().map(|(_, data)| data.len()).sum()) {
        Err(Error::Modeled(full)) => {
            return problem(
                "SERVICE_QUOTA_EXCEEDED_EXCEPTION",
                full.fault.message,
                json!({}),
            );
        }
        found => found?,
    }
    for (key, data) in objects {
        let id = issue(q, "hex:32")?;
        exactly_one(tx.execute(
            "INSERT INTO aws_dx_assets(id,revision,name,size,created_ms,updated_ms,data) VALUES(?,?,?,?,?,?,?)",
            params![id, job.revision_arn, key, data.len() as i64, now, now, data],
        ))?;
    }
    Ok(None)
}

/// Copy assets to objects. Every permission and asset is checked before the
/// first write, and a refused write takes back the earlier ones of the job.
fn export(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    job: &Job,
    destinations: &[&Fields],
) -> Result<Problem> {
    let region = &q.call.region;
    let mut targets = Vec::new();
    let mut seen = BTreeSet::new();
    for destination in destinations {
        let id = text(destination, "AssetId");
        let path = revision_path(&job.data_set, &job.revision);
        let asset_arn = arn(q, &format!("{path}/assets/{id}"));
        q.auth.action("dataexchange:GetAsset", &asset_arn)?;
        let about = json!({"ResourceType": "ASSET", "ResourceId": id});
        let found = tx
            .query_row(
                "SELECT name,data FROM aws_dx_assets WHERE revision=? AND id=?",
                [&job.revision_arn, id],
                |row| Ok((row.get::<_, String>(0)?, row.get::<_, Vec<u8>>(1)?)),
            )
            .optional()?;
        let Some((name, data)) = found else {
            return problem(
                "RESOURCE_NOT_FOUND_EXCEPTION",
                "The asset no longer exists in the revision.",
                about,
            );
        };
        let bucket = text(destination, "Bucket");
        let key = match destination.get("Key") {
            Some(Raw::String(key)) => key.clone(),
            _ => name,
        };
        let decision = q.auth.decide("s3:PutObject", &object_arn(bucket, &key))?;
        if decision != "allowed" {
            return problem(
                "ACCESS_DENIED_EXCEPTION",
                format!("IAM evaluation of s3:PutObject: {decision}"),
                about,
            );
        }
        if !seen.insert((bucket, key.clone())) {
            return problem(
                "VALIDATION_EXCEPTION",
                "Two destinations of the job name the same bucket and key.",
                about,
            );
        }
        targets.push((bucket, key, data));
    }
    let store = platform(q);
    tx.execute_batch("SAVEPOINT dx_export")?;
    for (bucket, key, data) in targets {
        let refused = if !store.bucket(tx, region, bucket)? {
            (
                "RESOURCE_NOT_FOUND_EXCEPTION",
                "The destination bucket does not exist in this Region.",
            )
        } else {
            match store.store(tx, region, bucket, &key, "application/octet-stream", &data) {
                Ok(()) => continue,
                Err(error) if error.fault.kind == "internal" => return Err(error.into()),
                Err(_) => (
                    "SERVICE_QUOTA_EXCEEDED_EXCEPTION",
                    "The local S3 store refused the object write.",
                ),
            }
        };
        tx.execute_batch("ROLLBACK TO dx_export; RELEASE dx_export")?;
        return problem(refused.0, refused.1, json!({}));
    }
    tx.execute_batch("RELEASE dx_export")?;
    Ok(None)
}
