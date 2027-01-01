//! Jobs and executions as rows. What a caller sees of their states depends on
//! other rows, so the states are computed where the rows are read.
use crate::iot::not_found;
use rusqlite::{Connection, OptionalExtension, Transaction, params, params_from_iter, types};
use serde_json::{Map, Value};
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::document,
    raw::{Raw, encode},
    references::Result,
    store::{self, Error::Database, write::exactly_one},
    value::Failure,
};

/// Whether the thing of an execution still exists.
macro_rules! live {
    () => {
        "EXISTS (SELECT 1 FROM aws_catalog_resources r WHERE r.service='iot' AND r.region=x.region AND r.kind='thing' AND r.parent='' AND r.id=x.thing_id)"
    };
}
/// A pending execution whose thing was deleted is REMOVED.
macro_rules! effective {
    () => {
        concat!(
            "CASE WHEN x.status IN ('QUEUED','IN_PROGRESS') AND NOT ",
            live!(),
            " THEN 'REMOVED' ELSE x.status END"
        )
    };
}
/// A snapshot job that was not canceled is COMPLETED once no execution is
/// pending.
macro_rules! job_effective {
    () => {
        concat!(
            "CASE WHEN j.status='CANCELED' THEN 'CANCELED' WHEN EXISTS (SELECT 1 FROM aws_iot_job_executions x WHERE x.region=j.region AND x.job_id=j.job_id AND x.status IN ('QUEUED','IN_PROGRESS') AND ",
            live!(),
            ") THEN 'IN_PROGRESS' ELSE 'COMPLETED' END"
        )
    };
}
pub(super) const LIVE: &str = live!();
pub(super) const EFFECTIVE: &str = effective!();
pub(super) const JOB_EFFECTIVE: &str = job_effective!();

const JOB: &str = concat!(
    "SELECT j.rowid, j.job_id, ",
    job_effective!(),
    ", j.force_canceled, j.targets, j.document, j.description, j.reason_code, j.comment, j.created_ms, j.updated_ms,
 (SELECT MAX(x.updated_ms) FROM aws_iot_job_executions x WHERE x.region=j.region AND x.job_id=j.job_id) FROM aws_iot_jobs j WHERE "
);
const EXECUTION: &str = concat!(
    "SELECT x.rowid, x.job_id, x.thing_name, x.thing_id, ",
    effective!(),
    ", x.force_canceled, x.details, x.queued_ms, x.started_ms, x.updated_ms, x.version FROM aws_iot_job_executions x WHERE "
);

pub(super) struct Job {
    pub seq: i64,
    pub id: String,
    pub status: String,
    pub force_canceled: bool,
    pub targets: Value,
    pub document: String,
    pub description: Option<String>,
    pub reason_code: Option<String>,
    pub comment: Option<String>,
    pub created: i64,
    pub updated: i64,
    latest: Option<i64>,
}

impl Job {
    /// A job ends with the last change of its executions.
    pub fn completed(&self) -> Option<i64> {
        (self.status == "COMPLETED").then(|| self.latest.unwrap_or(0).max(self.created))
    }
}

pub(super) struct Execution {
    pub seq: i64,
    pub job: String,
    pub thing: String,
    pub thing_id: String,
    pub status: String,
    pub force_canceled: bool,
    pub details: Option<Map<String, Value>>,
    pub queued: i64,
    pub started: Option<i64>,
    pub updated: i64,
    pub version: i64,
}

const CORRUPT: store::Error = store::Error::Invalid("corrupt AWS IoT job state");

pub(super) fn jobs(db: &Connection, tail: &str, args: Vec<types::Value>) -> Result<Vec<Job>> {
    let mut statement = db.prepare(&format!("{JOB}{tail}")).map_err(Database)?;
    let mut rows = statement.query(params_from_iter(args)).map_err(Database)?;
    let mut found = Vec::new();
    while let Some(row) = rows.next().map_err(Database)? {
        found.push(job(row).map_err(Database)?);
    }
    for job in &mut found {
        let Value::String(text) = &job.targets else {
            return Err(CORRUPT.into());
        };
        let targets: Vec<String> = serde_json::from_str(text).map_err(|_| CORRUPT)?;
        job.targets = targets.into();
    }
    Ok(found)
}

fn job(row: &rusqlite::Row<'_>) -> rusqlite::Result<Job> {
    Ok(Job {
        seq: row.get(0)?,
        id: row.get(1)?,
        status: row.get(2)?,
        force_canceled: row.get::<_, i64>(3)? == 1,
        targets: Value::String(row.get(4)?),
        document: row.get(5)?,
        description: row.get(6)?,
        reason_code: row.get(7)?,
        comment: row.get(8)?,
        created: row.get(9)?,
        updated: row.get(10)?,
        latest: row.get(11)?,
    })
}

pub(super) fn load(db: &Connection, region: &str, id: &str) -> Result<Job> {
    let args = vec![region.to_owned().into(), id.to_owned().into()];
    jobs(db, "j.region=? AND j.job_id=?", args)?
        .pop()
        .ok_or_else(|| not_found(format!("Job {id} does not exist.")).into())
}

/// How many executions of a job are in each state.
pub(super) fn counts(db: &Connection, region: &str, id: &str) -> Result<BTreeMap<String, i64>> {
    let mut statement = db
        .prepare(&format!(
            "SELECT {EFFECTIVE}, COUNT(*) FROM aws_iot_job_executions x WHERE x.region=? AND x.job_id=? GROUP BY 1"
        ))
        .map_err(Database)?;
    statement
        .query_map([region, id], |row| Ok((row.get(0)?, row.get(1)?)))
        .and_then(Iterator::collect)
        .map_err(|error| Database(error).into())
}

pub(super) fn executions(
    db: &Connection,
    tail: &str,
    args: Vec<types::Value>,
) -> Result<Vec<Execution>> {
    let mut statement = db
        .prepare(&format!("{EXECUTION}{tail}"))
        .map_err(Database)?;
    let mut rows = statement.query(params_from_iter(args)).map_err(Database)?;
    let mut found = Vec::new();
    while let Some(row) = rows.next().map_err(Database)? {
        let (mut execution, details) = execution(row).map_err(Database)?;
        if let Some(text) = details {
            execution.details = serde_json::from_str(&text).map_err(|_| CORRUPT)?;
        }
        found.push(execution);
    }
    Ok(found)
}

fn execution(row: &rusqlite::Row<'_>) -> rusqlite::Result<(Execution, Option<String>)> {
    let execution = Execution {
        seq: row.get(0)?,
        job: row.get(1)?,
        thing: row.get(2)?,
        thing_id: row.get(3)?,
        status: row.get(4)?,
        force_canceled: row.get::<_, i64>(5)? == 1,
        details: None,
        queued: row.get(7)?,
        started: row.get(8)?,
        updated: row.get(9)?,
        version: row.get(10)?,
    };
    Ok((execution, row.get(6)?))
}

pub(super) fn load_execution(
    db: &Connection,
    region: &str,
    job: &str,
    thing: &str,
) -> Result<Execution> {
    let args = [region, job, thing].map(|text| text.to_owned().into());
    executions(
        db,
        "x.region=? AND x.job_id=? AND x.thing_name=?",
        args.into(),
    )?
    .pop()
    .ok_or_else(|| no_execution(job, thing).into())
}

pub(super) fn no_execution(job: &str, thing: &str) -> Failure {
    not_found(format!("Job {job} has no execution on thing {thing}."))
}

/// The pending executions of a thing: those that run before those that wait,
/// each in the order in which they were created.
pub(super) fn pending(db: &Connection, region: &str, thing_id: &str) -> Result<Vec<Execution>> {
    executions(
        db,
        "x.region=? AND x.thing_id=? AND x.status IN ('IN_PROGRESS','QUEUED') ORDER BY x.status='QUEUED', x.queued_ms, x.rowid",
        vec![region.to_owned().into(), thing_id.to_owned().into()],
    )
}

/// Write the new state of an execution under the next version. The version
/// that was read must still be the stored one.
pub(super) fn save(tx: &Transaction<'_>, region: &str, x: &Execution) -> Result<()> {
    let details = match &x.details {
        Some(details) => {
            let fields = document(&Value::Object(details.clone()))?;
            let data = encode(&Raw::Object(fields)).map_err(Failure::from)?;
            Some(String::from_utf8(data).map_err(|_| CORRUPT)?)
        }
        None => None,
    };
    exactly_one(tx.execute(
        "UPDATE aws_iot_job_executions SET status=?, force_canceled=?, details=?, started_ms=?, updated_ms=?, version=version+1
         WHERE region=? AND job_id=? AND thing_name=? AND version=?",
        params![
            x.status,
            i64::from(x.force_canceled),
            details,
            x.started,
            x.updated,
            region,
            x.job,
            x.thing,
            x.version
        ],
    ))?;
    Ok(())
}

pub(super) fn exists(db: &Connection, region: &str, id: &str) -> Result<bool> {
    db.query_row(
        "SELECT 1 FROM aws_iot_jobs WHERE region=? AND job_id=?",
        [region, id],
        |_| Ok(()),
    )
    .optional()
    .map(|found| found.is_some())
    .map_err(|error| Database(error).into())
}

/// The name of the live thing group with this identifier.
pub(super) fn group_name(db: &Connection, region: &str, id: &str) -> Result<Option<String>> {
    db.query_row(
        "SELECT name FROM aws_catalog_resources WHERE service='iot' AND region=? AND kind='thingGroup' AND parent='' AND id=?",
        [region, id],
        |row| row.get(0),
    )
    .optional()
    .map_err(|error| Database(error).into())
}

/// What a Region holds: jobs, executions and the bytes of its texts.
pub(super) fn held(db: &Connection, region: &str) -> Result<(i64, i64, i64)> {
    db.query_row(
        "SELECT (SELECT COUNT(*) FROM aws_iot_jobs WHERE region=?1), (SELECT COUNT(*) FROM aws_iot_job_executions WHERE region=?1),
         (SELECT COALESCE(SUM(length(CAST(job_id AS BLOB)) + length(CAST(targets AS BLOB)) + length(CAST(document AS BLOB)) + COALESCE(length(CAST(description AS BLOB)),0)
          + COALESCE(length(CAST(reason_code AS BLOB)),0) + COALESCE(length(CAST(comment AS BLOB)),0)),0) FROM aws_iot_jobs WHERE region=?1)",
        [region],
        |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
    )
    .map_err(|error| Database(error).into())
}

/// The names and identifiers of the live things of a group, as added.
pub(super) fn members(db: &Connection, region: &str, group: &str) -> Result<Vec<(String, String)>> {
    db.prepare(
        "SELECT r.name, r.id FROM aws_iot_group_members m JOIN aws_catalog_resources r
         ON r.service='iot' AND r.region=m.region AND r.kind='thing' AND r.parent='' AND r.id=m.thing_id
         WHERE m.region=? AND m.group_id=? ORDER BY m.rowid",
    )
    .and_then(|mut statement| {
        statement
            .query_map([region, group], |row| Ok((row.get(0)?, row.get(1)?)))?
            .collect()
    })
    .map_err(|error| Database(error).into())
}
