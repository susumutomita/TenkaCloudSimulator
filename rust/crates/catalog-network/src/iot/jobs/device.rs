//! The data plane of AWS IoT Jobs: what a device reads and reports about the
//! executions of its thing.
use super::{
    executions::{NUMBER, check_number, details, integer, transition},
    store::{self as jobs, Execution, no_execution},
    validate::from,
};
use crate::iot::{millis, named, refuse, registered};
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{Input, reply, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{Error::Database, Row},
};

/// The times of the data plane are whole seconds.
fn summary(x: &Execution) -> Value {
    let mut out = json!({
        "jobId": x.job, "queuedAt": x.queued / 1000, "lastUpdatedAt": x.updated / 1000, "versionNumber": x.version, "executionNumber": NUMBER,
    });
    if let Some(started) = x.started {
        out["startedAt"] = (started / 1000).into();
    }
    out
}

fn shown(x: &Execution, document: Option<String>) -> Value {
    let mut out = summary(x);
    out["thingName"] = x.thing.as_str().into();
    out["status"] = x.status.as_str().into();
    if let Some(details) = &x.details {
        out["statusDetails"] = details.clone().into();
    }
    if let Some(document) = document {
        out["jobDocument"] = document.into();
    }
    out
}

fn document(db: &Connection, region: &str, job: &str) -> Result<String> {
    db.query_row(
        "SELECT document FROM aws_iot_jobs WHERE region=? AND job_id=?",
        [region, job],
        |row| row.get(0),
    )
    .map_err(|error| Database(error).into())
}

fn authorized<'a>(q: &mut Lookup<'a, '_, '_, '_>) -> Result<&'a str> {
    let thing = text(q.input, "thingName");
    q.auth.authorize(&named(q, "thing", thing))?;
    Ok(thing)
}

fn live(q: &Lookup<'_, '_, '_, '_>, db: &Connection, thing: &str) -> Result<Row> {
    let own = named(q, "thing", thing);
    registered(db, &q.call.region, q.env.account, &own, "thing")
}

pub(super) fn pending(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let thing = authorized(q)?;
    let live = live(q, q.db, thing)?;
    let (running, queued): (Vec<_>, Vec<_>) = jobs::pending(q.db, &q.call.region, &live.id)?
        .into_iter()
        .partition(|x| x.status == "IN_PROGRESS");
    let list = |found: &[Execution]| found.iter().map(summary).collect::<Vec<_>>();
    reply(
        q,
        &json!({"inProgressJobs": list(&running), "queuedJobs": list(&queued)}),
    )
}

/// Take the execution that runs, or else start the one that waits longest.
pub(super) fn start(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let thing = authorized(q)?;
    let region = q.call.region.as_str();
    let now = millis(q.env.now);
    let tx = mutation::begin(q.call.request, q.db)?;
    let live = live(q, &tx, thing)?;
    let mut out = json!({});
    if let Some(mut x) = jobs::pending(&tx, region, &live.id)?.into_iter().next() {
        if x.status == "QUEUED" {
            x.status = "IN_PROGRESS".into();
            x.force_canceled = false;
            x.started = Some(now);
            x.updated = now;
            if let Some(details) = details(q.input)? {
                x.details = Some(details);
            }
            jobs::save(&tx, region, &x)?;
            x.version += 1;
        }
        let document = document(&tx, region, &x.job)?;
        out["execution"] = shown(&x, Some(document));
    }
    mutation::commit(q.call.request, tx)?;
    reply(q, &out)
}

pub(super) fn describe(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let thing = authorized(q)?;
    let region = q.call.region.as_str();
    let live = live(q, q.db, thing)?;
    let job = text(q.input, "jobId");
    let x = if job == "$next" {
        match jobs::pending(q.db, region, &live.id)?.into_iter().next() {
            Some(next) => next,
            None => return reply(q, &json!({})),
        }
    } else {
        own(q.db, region, job, thing, &live)?
    };
    check_number(input, &x.job, thing)?;
    let document = if q.input.get("includeJobDocument") == Some(&Raw::Bool(false)) {
        None
    } else {
        Some(document(q.db, region, &x.job)?)
    };
    reply(q, &json!({"execution": shown(&x, document)}))
}

/// The execution of this thing and not of a former one with its name.
fn own(db: &Connection, region: &str, job: &str, thing: &str, live: &Row) -> Result<Execution> {
    let x = jobs::load_execution(db, region, job, thing)?;
    if x.thing_id != live.id {
        return Err(no_execution(job, thing).into());
    }
    Ok(x)
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (fields, region) = (q.input, q.call.region.as_str());
    let (job, status) = (text(fields, "jobId"), text(fields, "status"));
    let thing = authorized(q)?;
    let now = millis(q.env.now);
    let tx = mutation::begin(q.call.request, q.db)?;
    let live = live(q, &tx, thing)?;
    let mut x = own(&tx, region, job, thing, &live)?;
    check_number(input, job, thing)?;
    if let Some(expected) = integer(input, "expectedVersion").filter(|n| *n != x.version) {
        return Err(refuse(format!(
            "VersionMismatch: the job execution is at version {}, not {expected}.",
            x.version
        ))
        .into());
    }
    if !from(status).contains(&x.status.as_str()) {
        return Err(transition(format!(
            "The job execution cannot change from {} to {status}.",
            x.status
        ))
        .into());
    }
    x.status = status.into();
    x.force_canceled = false;
    x.started = x.started.or(Some(now));
    x.updated = now;
    if let Some(details) = details(fields)? {
        x.details = Some(details);
    }
    jobs::save(&tx, region, &x)?;
    let asked = |member: &str| fields.get(member) == Some(&Raw::Bool(true));
    let mut out = json!({});
    if asked("includeJobExecutionState") {
        out["executionState"] = json!({"status": status, "versionNumber": x.version + 1});
        if let Some(details) = x.details {
            out["executionState"]["statusDetails"] = details.into();
        }
    }
    if asked("includeJobDocument") {
        out["jobDocument"] = document(&tx, region, job)?.into();
    }
    mutation::commit(q.call.request, tx)?;
    reply(q, &out)
}
