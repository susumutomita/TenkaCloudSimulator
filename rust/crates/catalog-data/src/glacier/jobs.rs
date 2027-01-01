//! Start, describe and list the retrieval jobs of a vault.
use super::{
    Ruled, authorize, count, expire, identifier, invalid,
    job::{Action, COLUMNS, Job, Wanted, bounds, timestamp},
    limit, millis, room, tree, vault, whole,
};
use rusqlite::{Transaction, params};
use serde::Serialize;
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::{Input, fault, missing, refuse, reply, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{
        self, Row, fingerprint,
        page::{page_after, page_token},
        read, write,
    },
    value::{Canonical, Failure},
};

const PER_VAULT: i64 = 50;
const ID: usize = 92;
const POLICY_WINDOW: i64 = 60 * 60 * 1000;

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Item {
    archive_id: String,
    archive_description: String,
    creation_date: String,
    size: i64,
    #[serde(rename = "SHA256TreeHash")]
    hash: String,
}

#[derive(Serialize)]
struct Inventory<'a> {
    #[serde(rename = "VaultARN")]
    vault: &'a str,
    #[serde(rename = "InventoryDate")]
    date: String,
    #[serde(rename = "ArchiveList")]
    archives: Vec<Item>,
}

/// The inventory of the vault as job output. It is taken here, when a job asks
/// for it: after a write, or the first time, the vault records the new
/// snapshot and its date. Without a write its date stays as it is.
fn inventory(tx: &Transaction<'_>, mut vault: Row, now: i64) -> Result<Vec<u8>> {
    let mut statement = tx.prepare(
        "SELECT id, description, created, size, tree_hash FROM aws_glacier_archives WHERE vault=? ORDER BY seq",
    )?;
    let archives = statement
        .query_map([&vault.arn], |row| {
            Ok(Item {
                archive_id: row.get(0)?,
                archive_description: row.get(1)?,
                creation_date: row.get(2)?,
                size: row.get(3)?,
                hash: row.get(4)?,
            })
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let written: i64 = tx.query_row(
        "SELECT count(*) FROM aws_glacier_vault_writes WHERE vault=?",
        [&vault.arn],
        |row| row.get(0),
    )?;
    let mut date = text(&vault.document, "LastInventoryDate").to_owned();
    if written > 0 || date.is_empty() {
        date = timestamp(now)?;
        let size: i64 = archives.iter().map(|item| item.size).sum();
        let document = &mut vault.document;
        document.insert("LastInventoryDate".into(), Raw::String(date.clone()));
        document.insert(
            "NumberOfArchives".into(),
            Raw::Number(archives.len().to_string()),
        );
        document.insert("SizeInBytes".into(), Raw::Number(size.to_string()));
        write::update_row(tx, &vault)?;
        tx.execute(
            "DELETE FROM aws_glacier_vault_writes WHERE vault=?",
            [&vault.arn],
        )?;
    }
    let inventory = Inventory {
        vault: &vault.arn,
        date,
        archives,
    };
    serde_json::to_vec(&inventory).map_err(|_| internal().into())
}

/// The bytes per hour that the policy of the Region allows, when it sets any.
fn hourly(tx: &Transaction<'_>, region: &str) -> Result<Option<i64>> {
    let policy = match read::find(tx, "glacier", region, "dataRetrievalPolicy", "", "default") {
        Ok(policy) => policy,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => return Ok(None),
        Err(error) => return Err(error.into()),
    };
    let Some(Raw::Array(rules)) = policy
        .document
        .get("Rules")
        .filter(|rules| count(rules) > 0)
    else {
        return Ok(None);
    };
    for rule in rules {
        if let Raw::Object(rule) = rule
            && text(rule, "Strategy") == "BytesPerHour"
        {
            let limit = rule.get("BytesPerHour").and_then(whole);
            return Ok(Some(limit.ok_or_else(internal)?));
        }
    }
    Ok(None)
}

/// The part of the archive that the job retrieves.
fn part(range: Option<&str>, size: i64) -> Ruled<(i64, i64)> {
    let Some(range) = range else {
        return Ok((0, size - 1));
    };
    let Some((start, end)) = bounds(range) else {
        return Err(invalid(
            "RetrievalByteRange must have the form StartByteValue-EndByteValue.",
        ));
    };
    if start > end || end >= size || !tree::megabyte_aligned(start, end, size) {
        return Err(invalid(
            "RetrievalByteRange must lie inside the archive and be megabyte aligned: the start divisible by 1 MiB, and the end plus 1 divisible by 1 MiB or equal to the archive size.",
        ));
    }
    Ok((start, end))
}

/// Copy the requested bytes into the job, so the archive may be deleted
/// afterwards without changing it.
fn retrieve(
    tx: &Transaction<'_>,
    job: &mut Job,
    range: Option<&str>,
    region: &str,
    now: i64,
) -> Result<()> {
    let found = tx.query_row(
        "SELECT description, size, tree_hash, body FROM aws_glacier_archives WHERE vault=? AND id=?",
        [&job.vault, &job.archive],
        |row| {
            Ok((
                row.get::<_, String>(0)?,
                row.get::<_, i64>(1)?,
                row.get::<_, String>(2)?,
                row.get::<_, Vec<u8>>(3)?,
            ))
        },
    );
    let body;
    (
        job.archive_description,
        job.archive_size,
        job.archive_hash,
        body,
    ) = match found {
        Err(rusqlite::Error::QueryReturnedNoRows) => {
            return Err(missing(format!("The archive ID was not found: {}", job.archive)).into());
        }
        found => found?,
    };
    (job.start, job.end) = part(range, job.archive_size)?;
    job.output = body
        .get(job.start as usize..=job.end as usize)
        .ok_or_else(internal)?
        .to_vec();
    if tree::aligned(job.start, job.end, job.archive_size) {
        job.range_hash = tree::hash(&job.output);
    }
    // A policy by the hour limits Standard retrievals only.
    if job.tier != "Standard" {
        return Ok(());
    }
    let Some(limit) = hourly(tx, region)? else {
        return Ok(());
    };
    let recent: i64 = tx.query_row(
        "SELECT coalesce(sum(range_end-range_start+1),0) FROM aws_glacier_jobs
 WHERE region=? AND action='ArchiveRetrieval' AND tier='Standard' AND created_ms>?",
        params![region, now - POLICY_WINDOW],
        |row| row.get(0),
    )?;
    if recent.saturating_add(job.output.len() as i64) > limit {
        return Err(refuse(
            "PolicyEnforcedException",
            "InitiateJob request denied by current data retrieval policy.",
        )
        .into());
    }
    Ok(())
}

pub(super) fn initiate(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = authorize(q)?;
    let none = Fields::new();
    let wanted = Wanted::read(match q.input.get("jobParameters") {
        Some(Raw::Object(parameters)) => parameters,
        _ => &none,
    })?;
    let (now, action, range) = (millis(q), wanted.action, wanted.range.clone());
    let mut job = wanted.start(identifier(q, ID)?, &arn, now);
    let region = &q.call.region;
    let tx = mutation::begin(q.call.request, q.db)?;
    let vault = vault(&tx, &arn)?;
    expire(&tx, region, now)?;
    let held: i64 = tx.query_row(
        "SELECT count(*) FROM aws_glacier_jobs WHERE vault=?",
        [&arn],
        |row| row.get(0),
    )?;
    if held >= PER_VAULT {
        return Err(limit(
            "The simulator holds at most 50 jobs per vault; a job leaves 24 hours after it completes.",
        ));
    }
    match action {
        Action::Archive => retrieve(&tx, &mut job, range.as_deref(), region, now)?,
        Action::Inventory => job.output = inventory(&tx, vault, now)?,
    }
    room(&tx, region, job.output.len())?;
    job.seq = write::next_seq(&tx)?;
    job.insert(&tx, region)?;
    mutation::commit(q.call.request, tx)?;
    let location = format!(
        "/{}/vaults/{}/jobs/{}",
        q.env.account,
        text(q.input, "vaultName"),
        job.id
    );
    reply(q, &json!({"location": location, "jobId": job.id}))
}

pub(super) fn describe(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = authorize(q)?;
    vault(q.db, &arn)?;
    let now = millis(q);
    let job = Job::find(q.db, &arn, text(q.input, "jobId"), now, false)?;
    reply(q, &job.describe(now)?)
}

/// What a listing keeps. No local job fails, so `Failed` matches none.
struct Filter<'a> {
    limit: usize,
    status: Option<&'a str>,
    completed: Option<&'a str>,
}
impl<'a> Filter<'a> {
    fn read(input: &'a Fields) -> Ruled<Self> {
        let sent = |member: &str| match input.get(member) {
            Some(Raw::String(text)) => Some(text.as_str()),
            _ => None,
        };
        let limit = match sent("limit") {
            None => 50,
            Some(text) => text
                .parse::<usize>()
                .ok()
                .filter(|limit| (1..=50).contains(limit) && text == limit.to_string())
                .ok_or_else(|| invalid("limit must be an integer from 1 to 50."))?,
        };
        let status = sent("statuscode");
        if let Some(code) = status
            && !matches!(code, "InProgress" | "Succeeded" | "Failed")
        {
            return Err(invalid(format!("The job status code is not valid: {code}")));
        }
        let completed = sent("completed");
        if completed.is_some_and(|text| !matches!(text, "true" | "false")) {
            return Err(invalid("completed must be true or false."));
        }
        Ok(Self {
            limit,
            status,
            completed,
        })
    }
    fn keeps(&self, done: bool) -> bool {
        self.status
            .is_none_or(|status| status != "Failed" && (status == "Succeeded") == done)
            && self.completed.is_none_or(|text| (text == "true") == done)
    }
}

pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = authorize(q)?;
    let filter = Filter::read(q.input)?;
    // A marker continues only the listing it came from.
    let bound = |member: &str| {
        let value = q.input.get(member).cloned().unwrap_or(Raw::Null);
        (member.to_owned(), Canonical::Document(value))
    };
    let mut scope = BTreeMap::from([bound("statuscode"), bound("completed")]);
    scope.insert("vault".into(), Canonical::String(arn.clone()));
    let scope = fingerprint(&scope, &[]).map_err(Failure::from)?;
    let (name, region) = (q.call.name, &q.call.region);
    let mut after = 0;
    if let Some(Raw::String(marker)) = q.input.get("marker") {
        after = page_after(marker, name, region, &scope).ok_or_else(|| {
            fault(
                "token",
                "",
                "The marker does not belong to this ListJobs request.",
            )
        })?;
    }
    vault(q.db, &arn)?;
    let now = millis(q);
    let mut statement = q.db.prepare(&format!(
        "SELECT {COLUMNS}, NULL FROM aws_glacier_jobs WHERE vault=? AND seq>? AND expires_ms>? ORDER BY seq"
    ))?;
    let mut rows = statement.query(params![arn, after, now])?;
    let (mut jobs, mut out) = (Vec::<Value>::new(), json!({}));
    while let Some(row) = rows.next()? {
        let job = Job::scan(row)?;
        if !filter.keeps(now >= job.completes) {
            continue;
        }
        if jobs.len() == filter.limit {
            out["Marker"] = json!(page_token(name, region, &scope, after));
            break;
        }
        jobs.push(job.describe(now)?);
        after = job.seq;
    }
    out["JobList"] = Value::Array(jobs);
    reply(q, &out)
}
