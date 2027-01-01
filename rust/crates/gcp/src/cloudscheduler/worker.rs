//! Runs the jobs that are due. The attempts of a kind of target come one at a
//! time.
use super::jobs::{self, Job, Kind};
use super::rules::End;
use crate::delivery::{self, Outcome};
use crate::front::{Fault, Result};
use crate::jobs::{Next, Work, transact};
use crate::{PROJECT, moment, pubsub, rest::go_json};
use rusqlite::{Connection, OptionalExtension, Params, Transaction, params};
use std::{sync::Mutex, time::Duration};
use tenka_sim_core::Host;

/// The longest time without a look at the jobs, in milliseconds.
const IDLE: i64 = 60_000;

pub fn step(work: &Work<'_>, kind: Kind) -> Result<Next> {
    if work.begins() {
        work.transact(|tx| resume(tx, work.host, kind))?;
        return Ok(Next::Step);
    }
    run_next(work.db, work.host, kind, &|job| attempt(work, job))
}

/// Skips the times that passed while the simulator was stopped.
pub fn resume(tx: &Transaction<'_>, host: &dyn Host, kind: Kind) -> Result<()> {
    let now = host.unix_millis();
    let missed = params![PROJECT, kind as i64, now];
    for mut job in readable(tx, host, "project=? AND kind=? AND next<?", missed)? {
        job.plan.resume(&job.cron, now);
        job.save(tx)?;
    }
    Ok(())
}

/// The jobs that a condition selects. Those that cannot be read are left out
/// with a line in the log, so that they do not hold back the others.
fn readable(
    tx: &Transaction<'_>,
    host: &dyn Host,
    condition: &str,
    values: impl Params,
) -> Result<Vec<Job>> {
    let found = tx
        .prepare(&format!("{} {condition}", jobs::COLUMNS))?
        .query_map(values, jobs::read)?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let readable = found.into_iter().filter_map(|job| {
        job.inspect_err(|damage| host.log(&format!("Cloud Scheduler leaves out a job: {damage}")))
            .ok()
    });
    Ok(readable.collect())
}

/// Makes one attempt. No transaction is open during it. After a failure of the
/// simulator the same execution goes on with the next step.
pub fn run_next(
    db: &Mutex<Connection>,
    host: &dyn Host,
    kind: Kind,
    attempt: &dyn Fn(&Job) -> Result<Outcome>,
) -> Result<Next> {
    let (job, wait) = transact(db, |tx| take(tx, host, kind))?;
    let Some(job) = job else {
        return Ok(Next::In(Duration::from_millis(wait)));
    };
    let outcome = attempt(&job)?;
    transact(db, |tx| finish(tx, host.unix_nanos(), &job, &outcome))?;
    Ok(Next::Step)
}

/// Begins the attempt that is due, or returns the milliseconds until one is.
fn take(tx: &Transaction<'_>, host: &dyn Host, kind: Kind) -> Result<(Option<Job>, u64)> {
    const WAITING: &str = "project=? AND kind=? AND (paused=0 OR forced=1 OR started>0)";
    let now = host.unix_millis();
    let values = params![PROJECT, kind as i64, now];
    let due: Option<i64> = tx.query_row(
        &format!("SELECT min(due) FROM gcp_cloudscheduler_jobs WHERE {WAITING} AND due>?"),
        values,
        |r| r.get(0),
    )?;
    let wait = due.map_or(IDLE, |due| (due - now).min(IDLE));
    // Only the jobs that are due are read, with their schedules.
    let ready = format!("{WAITING} AND due<=? ORDER BY due, seq");
    let mut job = readable(tx, host, &ready, values)?.into_iter().next();
    if let Some(job) = &mut job {
        job.plan.attempt(&job.cron, now);
        job.save(tx)?;
    }
    Ok((job, wait as u64))
}

fn attempt(work: &Work<'_>, job: &Job) -> Result<Outcome> {
    if let Some(target) = &job.spec.pubsub_target {
        let published = work.transact(|tx| {
            let (topic, data) = (&target.topic_name, &target.data.0);
            pubsub::publish(tx, work.host, topic, data, &target.attributes)
        });
        return match published {
            Ok(_) => Ok(Outcome::new(200, "")),
            Err(Fault::Refused(refusal)) => Ok(Outcome::new(refusal.code, &refusal.message)),
            Err(failure) => Err(failure),
        };
    }
    let target = job.spec.app_engine_http_target.as_ref();
    let planned = moment::seconds(i128::from(job.plan.planned) * 1_000_000);
    let marks = [
        ("X-CloudScheduler", "true".to_owned()),
        ("X-CloudScheduler-JobName", job.id.clone()),
        ("X-CloudScheduler-ScheduleTime", planned),
    ];
    delivery::send(work, target.ok_or("a job has no target")?, &marks)
}

/// Records how an attempt ended, and plans a retry or the next execution. A job
/// that was changed meanwhile keeps its new plan.
fn finish(tx: &Transaction<'_>, now: i128, done: &Job, outcome: &Outcome) -> Result<()> {
    let found = tx
        .query_row(
            &format!("{} seq=? AND attempt=?", jobs::COLUMNS),
            [done.seq, done.plan.attempt],
            jobs::read,
        )
        .optional()?;
    let Some(job) = found else {
        return Ok(());
    };
    let mut job = job?;
    job.status = go_json(&outcome.status)?;
    let end = if outcome.is_ok() {
        End::Success
    } else if outcome.http == 503 && job.spec.app_engine_http_target.is_some() {
        End::Unready
    } else {
        End::Failure
    };
    job.plan.finish(&job.retry, end, now);
    job.save(tx)
}
