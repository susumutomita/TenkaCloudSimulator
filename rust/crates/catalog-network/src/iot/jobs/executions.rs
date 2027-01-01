//! The operations of an operator on the executions of a job.
use super::{
    Page, stamped,
    store::{self as jobs, EFFECTIVE, Execution},
    validate::no_namespace,
};
use crate::iot::{millis, named, not_found};
use rusqlite::types;
use serde_json::{Map, Value, json};
use tenka_sim_aws_catalog::{
    attach::{Input, fault, plain, reply, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::Error::Database,
    value::{Canonical, Failure},
};

/// A job runs once on each thing; executions are not retried.
pub(super) const NUMBER: i64 = 1;

pub(super) fn integer(input: &Input, member: &str) -> Option<i64> {
    match input.get(member) {
        Some(Canonical::Integer(n)) => Some(*n),
        _ => None,
    }
}

pub(super) fn details(fields: &Fields) -> Result<Option<Map<String, Value>>> {
    let Some(Raw::Object(details)) = fields.get("statusDetails") else {
        return Ok(None);
    };
    Ok(plain(details)?.as_object().cloned())
}

pub(super) fn check_number(input: &Input, job: &str, thing: &str) -> Result<()> {
    match integer(input, "executionNumber") {
        Some(n) if n != NUMBER => Err(not_found(format!(
            "Job execution {n} of job {job} on thing {thing} does not exist."
        ))
        .into()),
        _ => Ok(()),
    }
}

pub(super) fn transition(message: impl Into<String>) -> Failure {
    fault("validation", "InvalidStateTransitionException", message)
}

/// The job and the thing that a request names, after both are authorized.
fn subjects<'a>(q: &mut Lookup<'a, '_, '_, '_>, input: &Input) -> Result<(&'a str, &'a str)> {
    let fields = q.input;
    let (job, thing) = (text(fields, "jobId"), text(fields, "thingName"));
    for target in [named(q, "job", job), named(q, "thing", thing)] {
        q.auth.authorize(&target)?;
    }
    check_number(input, job, thing)?;
    Ok((job, thing))
}

pub(super) fn describe(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (job, thing) = subjects(q, input)?;
    let x = jobs::load_execution(q.db, &q.call.region, job, thing)?;
    let mut out = json!({
        "jobId": x.job, "status": x.status, "thingArn": named(q, "thing", &x.thing), "queuedAt": stamped(x.queued),
        "lastUpdatedAt": stamped(x.updated), "executionNumber": NUMBER, "versionNumber": x.version,
    });
    if x.status == "CANCELED" {
        out["forceCanceled"] = x.force_canceled.into();
    }
    if let Some(started) = x.started {
        out["startedAt"] = stamped(started).into();
    }
    if let Some(details) = x.details {
        out["statusDetails"] = json!({"detailsMap": details});
    }
    reply(q, &json!({"execution": out}))
}

fn summary(x: &Execution) -> Value {
    let mut out = json!({
        "status": x.status, "queuedAt": stamped(x.queued), "lastUpdatedAt": stamped(x.updated), "executionNumber": NUMBER,
    });
    if let Some(started) = x.started {
        out["startedAt"] = stamped(started).into();
    }
    out
}

pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (fields, region) = (q.input, q.call.region.as_str());
    let (job, thing) = (text(fields, "jobId"), text(fields, "thingName"));
    let of_job = q.call.name == "ListJobExecutionsForJob";
    let (own, key, value) = if of_job {
        (named(q, "job", job), "job_id", job)
    } else {
        (named(q, "thing", thing), "thing_name", thing)
    };
    q.auth.authorize(&own)?;
    no_namespace(fields)?;
    let page = Page::read(q, input)?;
    if of_job && !jobs::exists(q.db, region, job)? {
        return Err(not_found(format!("Job {job} does not exist.")).into());
    }
    let mut tail = format!("x.region=? AND x.{key}=? AND x.rowid>?");
    let mut args: Vec<types::Value> = vec![
        region.to_owned().into(),
        value.to_owned().into(),
        page.after.into(),
    ];
    if let Some(Raw::String(status)) = fields.get("status") {
        tail += &format!(" AND {EFFECTIVE}=?");
        args.push(status.clone().into());
    }
    if !of_job && let Some(Raw::String(job)) = fields.get("jobId") {
        tail += " AND x.job_id=?";
        args.push(job.clone().into());
    }
    tail += " ORDER BY x.rowid LIMIT ?";
    args.push((page.limit + 1).into());
    let mut found = jobs::executions(q.db, &tail, args)?;
    let next = page.close(q, &mut found, |x| x.seq);
    let items = found.iter().map(|x| {
        if of_job {
            json!({"thingArn": named(q, "thing", &x.thing), "jobExecutionSummary": summary(x)})
        } else {
            json!({"jobId": x.job, "jobExecutionSummary": summary(x)})
        }
    });
    let mut out = json!({"executionSummaries": items.collect::<Vec<_>>()});
    if let Some(next) = next {
        out["nextToken"] = next.into();
    }
    reply(q, &out)
}

/// Why an operator cannot cancel an execution in this state.
fn cancelable(x: &Execution, expected: Option<i64>, force: bool) -> Option<Failure> {
    if let Some(expected) = expected.filter(|n| *n != x.version) {
        return Some(fault(
            "validation",
            "VersionConflictException",
            format!(
                "The job execution is at version {}, not {expected}.",
                x.version
            ),
        ));
    }
    match x.status.as_str() {
        "QUEUED" => None,
        "IN_PROGRESS" if force => None,
        "IN_PROGRESS" => Some(transition(
            "The job execution is IN_PROGRESS; cancel it with force.",
        )),
        status => Some(transition(format!(
            "The job execution is {status} and cannot be canceled."
        ))),
    }
}

pub(super) fn change(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (job, thing) = subjects(q, input)?;
    let region = q.call.region.as_str();
    let force = q.input.get("force") == Some(&Raw::Bool(true));
    let now = millis(q.env.now);
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut x = jobs::load_execution(&tx, region, job, thing)?;
    if q.call.name == "DeleteJobExecution" {
        if x.status == "IN_PROGRESS" && !force {
            return Err(
                transition("The job execution is IN_PROGRESS; delete it with force.").into(),
            );
        }
        tx.execute(
            "DELETE FROM aws_iot_job_executions WHERE region=? AND job_id=? AND thing_name=?",
            [region, job, thing],
        )
        .map_err(Database)?;
    } else {
        if let Some(refusal) = cancelable(&x, integer(input, "expectedVersion"), force) {
            return Err(refusal.into());
        }
        x.status = "CANCELED".into();
        x.force_canceled = force;
        x.updated = now;
        if let Some(details) = details(q.input)? {
            x.details = Some(details);
        }
        jobs::save(&tx, region, &x)?;
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
