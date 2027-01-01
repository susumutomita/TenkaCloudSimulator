//! Jobs between S3 and a revision, from their creation to their cancellation.
use super::{
    Asset, ERROR_RESERVE, arn, bad_token, conflict, finalized, invalid, millis, page_size,
    read_only,
    request::{Kind, body},
    revision, room, timestamp,
};
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::{Value, json};
use std::collections::BTreeSet;
use tenka_sim_aws_catalog::{
    attach::{Input, issue, reply, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{Raw, encode},
    references::Result,
    store::{
        page::{page_after, page_token},
        write::exactly_one,
    },
    value::Failure,
};

const PER_REVISION: i64 = 64;
/// The documented lifetime of a job.
const RETENTION: i64 = 90 * 24 * 60 * 60 * 1000;
const LIST: &str = "ListJobs";

pub(super) struct Job {
    seq: i64,
    pub id: String,
    pub data_set: String,
    pub revision: String,
    pub revision_arn: String,
    pub kind: String,
    pub state: String,
    pub details: String,
    errors: String,
    created: i64,
    updated: i64,
}
const COLUMNS: &str =
    "seq,id,dataset,revid,revision,type,state,details,errors,created_ms,updated_ms";

/// A job older than its retention is gone for every reader. The next job
/// creation removes its row.
fn cutoff(now: i64) -> i64 {
    now - RETENTION
}

impl Job {
    fn scan(row: &rusqlite::Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            seq: row.get(0)?,
            id: row.get(1)?,
            data_set: row.get(2)?,
            revision: row.get(3)?,
            revision_arn: row.get(4)?,
            kind: row.get(5)?,
            state: row.get(6)?,
            details: row.get(7)?,
            errors: row.get(8)?,
            created: row.get(9)?,
            updated: row.get(10)?,
        })
    }

    pub fn load(db: &Connection, region: &str, id: &str, now: i64) -> Result<Self> {
        db.query_row(
            &format!("SELECT {COLUMNS} FROM aws_dx_jobs WHERE id=? AND region=? AND created_ms>?"),
            params![id, region, cutoff(now)],
            Self::scan,
        )
        .optional()?
        .ok_or_else(|| super::absent("JOB", id, "job"))
    }

    fn view(&self, q: &Lookup<'_, '_, '_, '_>) -> Result<Value> {
        let parse = |text: &str| serde_json::from_str::<Value>(text).map_err(|_| internal());
        let (details, errors) = (parse(&self.details)?, parse(&self.errors)?);
        if !details.is_object() || !errors.is_array() {
            return Err(internal().into());
        }
        let mut out = json!({
            "Arn": arn(q, &format!("jobs/{}", self.id)),
            "CreatedAt": timestamp(self.created)?,
            "Details": details,
            "Id": self.id,
            "State": self.state,
            "Type": self.kind,
            "UpdatedAt": timestamp(self.updated)?,
        });
        if errors != json!([]) {
            out["Errors"] = errors;
        }
        Ok(out)
    }
}

/// Ask IAM about the job that the request names.
pub(super) fn authorize(q: &mut Lookup<'_, '_, '_, '_>) -> Result<String> {
    let id = text(q.input, "JobId").to_owned();
    let target = arn(q, &format!("jobs/{id}"));
    q.auth.authorize(&target)?;
    Ok(id)
}

pub(super) fn get(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = authorize(q)?;
    let job = Job::load(q.db, &q.call.region, &id, millis(q))?;
    reply(q, &job.view(q)?)
}

pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let region = &q.call.region;
    let (data_set, revision) = (text(q.input, "DataSetId"), text(q.input, "RevisionId"));
    let scope = format!("{data_set}\0{revision}");
    let sent = text(q.input, "NextToken");
    let before = if sent.is_empty() {
        None
    } else {
        Some(page_after(sent, LIST, region, &scope).ok_or_else(bad_token)?)
    };
    let limit = page_size(q.input);
    let mut statement = q.db.prepare(&format!(
        "SELECT {COLUMNS} FROM aws_dx_jobs WHERE region=?1 AND created_ms>?2
 AND (?3='' OR dataset=?3) AND (?4='' OR revid=?4) AND (?5 IS NULL OR seq<?5) ORDER BY seq DESC LIMIT ?6"
    ))?;
    let since = cutoff(millis(q));
    let mut jobs = statement
        .query_map(
            params![region, since, data_set, revision, before, limit as i64 + 1],
            Job::scan,
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let more = jobs.len() > limit;
    jobs.truncate(limit);
    let items = jobs
        .iter()
        .map(|job| job.view(q))
        .collect::<Result<Vec<_>>>()?;
    let mut out = json!({"Jobs": items});
    if let Some(last) = jobs.last().filter(|_| more) {
        out["NextToken"] = json!(page_token(LIST, region, &scope, last.seq));
    }
    reply(q, &out)
}

pub(super) fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let kind = Kind::parse(text(q.input, "Type")).ok_or_else(internal)?;
    let Some(Raw::Object(details)) = q.input.get("Details") else {
        return Err(internal().into());
    };
    let body = body(details, kind).ok_or_else(internal)?;
    let (data_set, revision_id) = (text(body, "DataSetId"), text(body, "RevisionId"));
    let id = issue(q, "hex:32")?;
    // Ask IAM about the job to create before any state is read or disclosed.
    let target = arn(q, &format!("jobs/{id}"));
    q.auth.authorize(&target)?;
    let stored = encode(&Raw::Object(Fields::from([(
        kind.member().into(),
        Raw::Object(body.clone()),
    )])))
    .map_err(Failure::from)?;
    let stored = String::from_utf8(stored).map_err(|_| internal())?;
    let (now, region) = (millis(q), &q.call.region);
    let tx = mutation::begin(q.call.request, q.db)?;
    let (owner, found) = revision(&tx, region, data_set, revision_id)?;
    if text(&owner.document, "AssetType") != "S3_SNAPSHOT" {
        return Err(invalid("Only S3_SNAPSHOT data sets accept S3 asset jobs.").into());
    }
    if finalized(&found) && kind == Kind::Import {
        return Err(read_only(revision_id));
    }
    if kind == Kind::Export {
        let mut targets = BTreeSet::new();
        for entry in kind.entries(body) {
            let asset = Asset::load(&tx, &found.arn, text(entry, "AssetId"))?;
            let key = match text(entry, "Key") {
                "" => asset.name,
                key => key.to_owned(),
            };
            if !targets.insert((text(entry, "Bucket"), key)) {
                return Err(invalid(
                    "Two destinations of one export job name the same bucket and key.",
                )
                .into());
            }
        }
    }
    tx.execute("DELETE FROM aws_dx_jobs WHERE created_ms<=?", [cutoff(now)])?;
    let live: i64 = tx.query_row(
        "SELECT count(*) FROM aws_dx_jobs WHERE revision=?",
        [&found.arn],
        |row| row.get(0),
    )?;
    if live >= PER_REVISION {
        return Err(conflict(
            "REVISION",
            revision_id,
            format!("The simulator keeps at most {PER_REVISION} jobs per revision for 90 days."),
        ));
    }
    room(&tx, region, stored.len() + ERROR_RESERVE)?;
    exactly_one(tx.execute(
        "INSERT INTO aws_dx_jobs(id,region,revision,dataset,revid,type,state,details,errors,created_ms,updated_ms) VALUES(?,?,?,?,?,?,'WAITING',?,'[]',?,?)",
        params![id, region, found.arn, data_set, revision_id, kind.name(), stored, now, now],
    ))?;
    mutation::commit(q.call.request, tx)?;
    let job = Job {
        seq: 0,
        id,
        data_set: data_set.into(),
        revision: revision_id.into(),
        revision_arn: found.arn,
        kind: kind.name().into(),
        state: "WAITING".into(),
        details: stored,
        errors: "[]".into(),
        created: now,
        updated: now,
    };
    reply(q, &job.view(q)?)
}

pub(super) fn cancel(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = authorize(q)?;
    let now = millis(q);
    let tx = mutation::begin(q.call.request, q.db)?;
    if Job::load(&tx, &q.call.region, &id, now)?.state != "WAITING" {
        return Err(conflict(
            "JOB",
            &id,
            "Only a job in the WAITING state can be cancelled.",
        ));
    }
    exactly_one(tx.execute(
        "UPDATE aws_dx_jobs SET state='CANCELLED',updated_ms=? WHERE id=? AND state='WAITING'",
        params![now, id],
    ))?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
