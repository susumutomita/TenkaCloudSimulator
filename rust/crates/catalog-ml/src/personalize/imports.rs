//! Dataset import jobs. A job replaces or extends the interactions of its
//! dataset when it is created, or it is CREATE FAILED with the reason and
//! changes nothing.
use super::{interactions, invalid, no_control, row};
use rusqlite::{Transaction, params};
use serde_json::json;
use tenka_sim_aws_catalog::{
    admit,
    attach::{self, Checked, Input, Platform, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    personalize::{require_row, tags},
    project::Projection,
    raw::Raw,
    references::Result,
    store::{Row, read},
    value::{Failure, stamp},
};
use tenka_sim_rules::policy::lower;

const SERVICE: &str = "personalize.amazonaws.com";
/// The largest CSV object of one job. Not a limit of AWS.
const MAX_BYTES: i64 = 8 << 20;

pub fn check(input: &mut Fields) -> Checked {
    object(location(input))?;
    if input.get("publishAttributionMetricsToS3") == Some(&Raw::Bool(true)) {
        return Err(invalid(
            "publishAttributionMetricsToS3 needs a metric attribution, which the simulator does not support.",
        ));
    }
    Ok(())
}

fn location(input: &Fields) -> &str {
    match input.get("dataSource") {
        Some(Raw::Object(source)) => text(source, "dataLocation"),
        _ => "",
    }
}

/// The bucket and the key of one object.
fn object(location: &str) -> std::result::Result<(&str, &str), Failure> {
    let Some(path) = location.strip_prefix("s3://") else {
        return Err(invalid(
            "dataLocation must be an s3://bucket/key location of a CSV object in the simulator's S3.",
        ));
    };
    let (bucket, key) = path.split_once('/').unwrap_or((path, ""));
    if bucket.is_empty() || key.is_empty() || key.ends_with('/') {
        return Err(invalid(
            "dataLocation must name one CSV object; importing every file of a folder is not supported by the simulator.",
        ));
    }
    no_control("dataLocation", location)?;
    Ok((bucket, key))
}

pub fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = q.input;
    let (name, dataset, role) = (
        text(input, "jobName"),
        text(input, "datasetArn"),
        text(input, "roleArn"),
    );
    let source = object(location(input))?;
    let mode = match text(input, "importMode") {
        "" => "FULL",
        mode => mode,
    };
    let arn = attach::arn(q, "datasetImportJob", name)?;
    q.auth.authorize(dataset)?;
    q.auth.authorize(&arn)?;
    if !role.is_empty() {
        q.auth.action("iam:PassRole", role)?;
    }
    let mut job = row(&q.call.region, "datasetImportJob", name, &arn);
    job.tags = tags(q, &arn)?;
    let platform = attach::platform(q);
    let resource = attach::resource(q, &job.kind)?;
    let now = stamp::format(q.env.now);
    let tx = mutation::begin(q.call.request, q.db)?;
    let target = target(&tx, &job.region, dataset, mode)?;
    let mut document = json!({
        "jobName": name, "datasetImportJobArn": arn, "datasetArn": dataset,
        "dataSource": {"dataLocation": location(input)}, "importMode": mode,
        "creationDateTime": now, "lastUpdatedDateTime": now, "status": "ACTIVE",
    });
    if !role.is_empty() {
        document["roleArn"] = role.into();
    }
    if input.contains_key("publishAttributionMetricsToS3") {
        document["publishAttributionMetricsToS3"] = false.into();
    }
    if let Err(reason) = load(&tx, platform, &target, role, source, mode)? {
        document["status"] = "CREATE FAILED".into();
        document["failureReason"] = reason.into();
    }
    job.document = attach::document(&document)?;
    admit::insert(&tx, resource, &mut job, None)?;
    mutation::commit(q.call.request, tx)?;
    Ok(out.output(&job)?)
}

/// The dataset that an import of this mode may fill.
fn target(tx: &Transaction<'_>, region: &str, arn: &str, mode: &str) -> Result<Row> {
    let dataset = require_row(tx, region, "dataset", arn)?;
    let kind = text(&dataset.document, "datasetType");
    if lower(kind) != "interactions" {
        return Err(invalid(format!(
            "The simulator imports only into Interactions datasets; {arn} is a {kind} dataset."
        ))
        .into());
    }
    let imported = || -> Result<bool> {
        let jobs = read::list(tx, super::MODEL, region, "datasetImportJob", "")?;
        Ok(jobs.iter().any(|job| {
            text(&job.document, "datasetArn") == arn && text(&job.document, "status") == "ACTIVE"
        }))
    };
    if mode == "INCREMENTAL" && !imported()? {
        return Err(invalid(
            "The dataset has no bulk records yet; the first import must use the FULL import mode.",
        )
        .into());
    }
    Ok(dataset)
}

/// Read and store the interactions of a job. The inner error is the failure
/// reason of the job.
fn load(
    tx: &Transaction<'_>,
    platform: &dyn Platform,
    dataset: &Row,
    role: &str,
    (bucket, key): (&str, &str),
    mode: &str,
) -> Result<std::result::Result<(), String>> {
    let schema = text(&dataset.document, "schemaArn");
    let schema = require_row(tx, &dataset.region, "schema", schema)?;
    let fields = match interactions::fields(text(&schema.document, "schema")) {
        Ok(fields) => fields,
        Err(reason) => return Ok(Err(reason)),
    };
    if role.is_empty() {
        return Ok(Err(
            "The simulator reads S3 only with the job's IAM service role; set roleArn.".into(),
        ));
    }
    let region = &dataset.region;
    let allows = match platform.job_role(tx, SERVICE, role, region, bucket) {
        Ok(allows) => allows,
        Err(failure) if failure.fault.kind == "internal" => return Err(failure.into()),
        Err(refusal) => return Ok(Err(refusal.fault.message)),
    };
    // The role is known to be one of this account.
    let name = role.rsplit_once('/').map_or(role, |(_, name)| name);
    let (home, path) = (
        format!("arn:aws:s3:::{bucket}"),
        format!("arn:aws:s3:::{bucket}/{key}"),
    );
    if !allows("s3:ListBucket", &home) {
        return Ok(Err(format!(
            "Access denied: role {name} may not list bucket {bucket}."
        )));
    }
    if !allows("s3:GetObject", &path) {
        return Ok(Err(format!(
            "Access denied: role {name} may not read {path}."
        )));
    }
    let Some(data) = platform.object(tx, region, bucket, key, MAX_BYTES)? else {
        return Ok(Err(format!(
            "The object {path} does not exist or is larger than {MAX_BYTES} bytes."
        )));
    };
    let count = |sql: &str| {
        tx.query_row(sql, [&dataset.arn], |row| row.get::<_, i64>(0))
            .map_err(tenka_sim_aws_catalog::store::Error::from)
    };
    let kept = if mode == "INCREMENTAL" {
        count("SELECT count(*) FROM aws_personalize_interactions WHERE dataset=?")?
    } else {
        0
    };
    let room = interactions::MAX_ROWS.saturating_sub(usize::try_from(kept).unwrap_or(usize::MAX));
    let events = match interactions::parse(&data, &fields, room) {
        Ok(events) => events,
        Err(reason) => return Ok(Err(reason)),
    };
    if mode == "FULL" {
        tx.execute(
            "DELETE FROM aws_personalize_interactions WHERE dataset=?",
            [&dataset.arn],
        )?;
    }
    let last =
        count("SELECT coalesce(max(seq),0) FROM aws_personalize_interactions WHERE dataset=?")?;
    let mut insert = tx.prepare(
        "INSERT INTO aws_personalize_interactions(dataset,seq,user_id,item_id,event_type,ts) VALUES(?,?,?,?,?,?)",
    )?;
    for (seq, event) in (last + 1..).zip(events) {
        insert.execute(params![
            dataset.arn,
            seq,
            event.user,
            event.item,
            event.kind,
            event.seconds
        ])?;
    }
    Ok(Ok(()))
}
