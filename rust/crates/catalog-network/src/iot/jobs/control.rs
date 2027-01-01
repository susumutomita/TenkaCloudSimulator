//! The operations of an operator on whole jobs.
use super::{
    Page,
    store::{self as jobs, JOB_EFFECTIVE, Job, LIVE},
    validate::no_namespace,
};
use crate::iot::registry::{arn, group_name, millis, request, row, sql, stamped, target};
use rusqlite::{Transaction, params, types};
use serde_json::{Value, json};
use std::collections::BTreeSet;
use tenka_sim_aws_catalog::{
    attach::{Input, fault, reply, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    value::Failure,
};

const MAX_JOBS: i64 = 100_000;
// These two bound the database of a team and are no quotas of AWS.
const MAX_EXECUTIONS: i64 = 10_000;
const MAX_STORED_BYTES: i64 = 32 << 20;

fn string<'a>(fields: &'a Fields, member: &str) -> Option<&'a str> {
    match fields.get(member) {
        Some(Raw::String(text)) => Some(text),
        _ => None,
    }
}

fn limit(message: String) -> Failure {
    fault("validation", "LimitExceededException", message)
}

/// Why a Region takes no further job of this size.
fn full(held: (i64, i64, i64), executions: usize, bytes: usize) -> Option<Failure> {
    let (jobs, kept, stored) = held;
    if jobs >= MAX_JOBS {
        Some(limit(format!("A Region holds at most {MAX_JOBS} jobs.")))
    } else if kept + executions as i64 > MAX_EXECUTIONS {
        Some(limit(format!(
            "The simulator keeps at most {MAX_EXECUTIONS} job executions per Region."
        )))
    } else if stored + bytes as i64 > MAX_STORED_BYTES {
        Some(limit(format!(
            "The simulator keeps at most {MAX_STORED_BYTES} bytes of job documents, targets and descriptions per Region."
        )))
    } else {
        None
    }
}

pub(super) fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = q.input;
    let id = text(input, "jobId");
    let own = arn(q, "job", id);
    q.auth.authorize(&own)?;
    let mut targets = Vec::new();
    if let Some(Raw::Array(items)) = input.get("targets") {
        for item in items {
            let Raw::String(target) = item else { continue };
            if !targets.contains(&target.as_str()) {
                targets.push(target.as_str());
            }
            q.auth.authorize(target)?;
        }
    }
    let description = string(input, "description");
    let tx = mutation::begin(q.call.request, q.db)?;
    if jobs::exists(&tx, &q.call.region, id)? {
        return Err(fault(
            "conflict",
            "ResourceAlreadyExistsException",
            format!("Job {id} already exists."),
        )
        .into());
    }
    let things = things(q, &tx, &targets)?;
    let list = json!(targets).to_string();
    let document = text(input, "document");
    let bytes = id.len() + list.len() + document.len() + description.map_or(0, str::len);
    if let Some(refusal) = full(jobs::held(&tx, &q.call.region)?, things.len(), bytes) {
        return Err(refusal.into());
    }
    let now = millis(q.env.now);
    tx.execute(
        "INSERT INTO aws_iot_jobs(region, job_id, status, force_canceled, targets, document, description, created_ms, updated_ms) VALUES(?,?,'IN_PROGRESS',0,?,?,?,?,?)",
        params![q.call.region, id, list, document, description, now, now],
    )
    .map_err(sql)?;
    for (name, thing) in things {
        tx.execute(
            "INSERT INTO aws_iot_job_executions(region, job_id, thing_name, thing_id, status, force_canceled, queued_ms, updated_ms, version) VALUES(?,?,?,?,'QUEUED',0,?,?,1)",
            params![q.call.region, id, name, thing, now, now],
        )
        .map_err(sql)?;
    }
    mutation::commit(q.call.request, tx)?;
    let mut out = json!({"jobArn": own, "jobId": id});
    if let Some(description) = description {
        out["description"] = description.into();
    }
    reply(q, &out)
}

/// The things that the targets name, each once: its name and identifier.
fn things(
    q: &Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    targets: &[&str],
) -> Result<Vec<(String, String)>> {
    let (region, account) = (q.call.region.as_str(), q.env.account);
    let mut things = Vec::new();
    let mut seen = BTreeSet::new();
    for arn in targets {
        let found = if target(arn).is_some_and(|t| t.kind == "thing") {
            let thing = row(tx, region, account, arn, "thing")?;
            vec![(thing.name, thing.id)]
        } else {
            let group = row(tx, region, account, arn, "thingGroup")?;
            jobs::members(tx, region, &group.id)?
        };
        things.extend(
            found
                .into_iter()
                .filter(|(name, _)| seen.insert(name.clone())),
        );
    }
    Ok(things)
}

fn summary(q: &Lookup<'_, '_, '_, '_>, job: &Job) -> Value {
    let mut out = json!({
        "jobArn": arn(q, "job", &job.id), "jobId": job.id, "targetSelection": "SNAPSHOT", "status": job.status,
        "createdAt": stamped(job.created), "lastUpdatedAt": stamped(job.updated), "isConcurrent": false,
    });
    if let Some(at) = job.completed() {
        out["completedAt"] = stamped(at).into();
    }
    out
}

pub(super) fn describe(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = text(q.input, "jobId");
    q.auth.authorize(&arn(q, "job", id))?;
    let job = jobs::load(q.db, &q.call.region, id)?;
    if q.call.name == "GetJobDocument" {
        return reply(q, &json!({"document": job.document}));
    }
    let counts = jobs::counts(q.db, &q.call.region, id)?;
    let count = |status: &str| counts.get(status).copied().unwrap_or(0);
    let mut out = summary(q, &job);
    out["targets"] = job.targets;
    out["jobProcessDetails"] = json!({
        "numberOfCanceledThings": count("CANCELED"), "numberOfSucceededThings": count("SUCCEEDED"),
        "numberOfFailedThings": count("FAILED"), "numberOfRejectedThings": count("REJECTED"),
        "numberOfQueuedThings": count("QUEUED"), "numberOfInProgressThings": count("IN_PROGRESS"),
        "numberOfRemovedThings": count("REMOVED"), "numberOfTimedOutThings": count("TIMED_OUT"),
    });
    if job.status == "CANCELED" {
        out["forceCanceled"] = job.force_canceled.into();
    }
    for (member, text) in [
        ("description", job.description),
        ("reasonCode", job.reason_code),
        ("comment", job.comment),
    ] {
        if let Some(text) = text {
            out[member] = text.into();
        }
    }
    reply(q, &json!({"job": out}))
}

pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    no_namespace(q.input)?;
    let page = Page::read(q, input)?;
    let mut tail = String::from("j.region=? AND j.rowid>?");
    let mut args: Vec<types::Value> = vec![q.call.region.clone().into(), page.after.into()];
    if let Some(status) = string(q.input, "status") {
        tail += &format!(" AND {JOB_EFFECTIVE}=?");
        args.push(status.to_owned().into());
    }
    let mut none = string(q.input, "targetSelection").is_some_and(|s| s != "SNAPSHOT");
    let mut group = string(q.input, "thingGroupName").map(str::to_owned);
    if let Some(id) = string(q.input, "thingGroupId") {
        // The identifier names the live group; its jobs list it by ARN.
        let name = group_name(q.db, &q.call.region, id)?;
        none |= name.is_none() || group.is_some() && group != name;
        group = group.or(name);
    }
    if none {
        tail += " AND 0";
    }
    if let Some(group) = group {
        tail += " AND EXISTS (SELECT 1 FROM json_each(j.targets) t WHERE t.value=?)";
        args.push(arn(q, "thinggroup", &group).into());
    }
    tail += " ORDER BY j.rowid LIMIT ?";
    args.push((page.limit + 1).into());
    let mut found = jobs::jobs(q.db, &tail, args)?;
    let next = page.close(q, &mut found, |job| job.seq);
    let mut out = json!({"jobs": found.iter().map(|job| summary(q, job)).collect::<Vec<_>>()});
    if let Some(next) = next {
        out["nextToken"] = next.into();
    }
    reply(q, &out)
}

pub(super) fn change(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (input, region) = (q.input, q.call.region.as_str());
    let id = text(input, "jobId");
    let own = arn(q, "job", id);
    q.auth.authorize(&own)?;
    let force = input.get("force") == Some(&Raw::Bool(true));
    let now = millis(q.env.now);
    let tx = mutation::begin(q.call.request, q.db)?;
    let job = jobs::load(&tx, region, id)?;
    let mut out = json!({});
    match q.call.name {
        "UpdateJob" => {
            if let Some(description) = string(input, "description") {
                tx.execute(
                    "UPDATE aws_iot_jobs SET description=?, updated_ms=? WHERE region=? AND job_id=?",
                    params![description, now, region, id],
                )
                .map_err(sql)?;
            }
        }
        "DeleteJob" => {
            if job.status == "IN_PROGRESS" && !force {
                return Err(fault(
                    "validation",
                    "InvalidStateTransitionException",
                    format!("Job {id} is IN_PROGRESS; delete it with force or after it is COMPLETED or CANCELED."),
                )
                .into());
            }
            tx.execute(
                "DELETE FROM aws_iot_jobs WHERE region=? AND job_id=?",
                [region, id],
            )
            .map_err(sql)?;
        }
        _ => {
            if job.status != "IN_PROGRESS" {
                return Err(request(format!(
                    "Job {id} is {}; only an IN_PROGRESS job can be canceled.",
                    job.status
                ))
                .into());
            }
            cancel(&tx, region, id, input, force, now)?;
            out = json!({"jobArn": own, "jobId": id});
            if let Some(description) = job.description {
                out["description"] = description.into();
            }
        }
    }
    mutation::commit(q.call.request, tx)?;
    reply(q, &out)
}

/// Executions that run go on unless the cancellation is forced.
fn cancel(
    tx: &Transaction<'_>,
    region: &str,
    id: &str,
    input: &Fields,
    force: bool,
    now: i64,
) -> Result<()> {
    tx.execute(
        "UPDATE aws_iot_jobs SET status='CANCELED', force_canceled=?, reason_code=?, comment=?, updated_ms=? WHERE region=? AND job_id=?",
        params![
            i64::from(force),
            string(input, "reasonCode"),
            string(input, "comment"),
            now,
            region,
            id
        ],
    )
    .map_err(sql)?;
    let statuses = if force {
        "('QUEUED','IN_PROGRESS')"
    } else {
        "('QUEUED')"
    };
    tx.execute(
        &format!(
            "UPDATE aws_iot_job_executions AS x SET force_canceled=?, status='CANCELED', version=version+1, updated_ms=?
             WHERE region=? AND job_id=? AND status IN {statuses} AND {LIVE}"
        ),
        params![i64::from(force), now, region, id],
    )
    .map_err(sql)?;
    Ok(())
}

#[test]
fn a_region_is_full_by_jobs_then_executions_then_bytes() {
    let why = |held, executions, bytes| full(held, executions, bytes).map(|f| f.fault.message);
    assert_eq!(why((99_999, 9_999, 0), 1, 32 << 20), None);
    let over = why((100_000, 10_000, 0), 1, 0);
    assert_eq!(over.as_deref(), Some("A Region holds at most 100000 jobs."));
    assert!(why((0, 9_999, 0), 2, 0).is_some_and(|m| m.contains("10000 job executions")));
    assert!(why((0, 0, 1), 0, 32 << 20).is_some_and(|m| m.contains("33554432 bytes")));
}
