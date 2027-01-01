//! The stored rows of agent runtimes, versions and endpoints, and the state
//! that they are in at a time.
use super::{not_found, string};
use rusqlite::{Connection, OptionalExtension, params};
use tenka_sim_aws_catalog::{
    attach::internal, dispatch::Fields, raw, references::Result, value::stamp,
};
use time::OffsetDateTime;

/// The simulator's time for every creation and update.
const SETTLE_MS: i64 = 2000;

pub fn millis(now: OffsetDateTime) -> i64 {
    now.unix_timestamp() * 1000 + i64::from(now.millisecond())
}

/// Stored milliseconds as a stored time of a reply.
pub fn time(ms: i64) -> raw::Raw {
    let time = OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000);
    string(stamp::format(time.unwrap_or(OffsetDateTime::UNIX_EPOCH)))
}

/// A change and what came of its code. A version that was deployed with a
/// problem, and the endpoint that moved to it, end as failed.
#[derive(Default)]
pub struct Change {
    pub pending: String,
    pub problem: String,
    pub at: i64,
}

impl Change {
    pub fn status(&self, now: i64) -> &str {
        if now < self.at + SETTLE_MS {
            &self.pending
        } else if self.problem.is_empty() {
            "READY"
        } else if self.pending == "CREATING" {
            "CREATE_FAILED"
        } else {
            "UPDATE_FAILED"
        }
    }
}

/// Whether a change has ended, well or not.
pub fn settled(status: &str) -> bool {
    !matches!(status, "CREATING" | "UPDATING")
}

pub struct Runtime {
    pub id: String,
    pub name: String,
    pub seq: i64,
    pub latest: i64,
    pub created: i64,
    pub identity: String,
}

pub struct Version {
    pub number: i64,
    pub change: Change,
    pub config: Fields,
}

pub struct Endpoint {
    pub name: String,
    pub id: String,
    pub seq: i64,
    pub description: Option<String>,
    pub target: i64,
    live: Option<i64>,
    pub change: Change,
    pub created: i64,
}

impl Endpoint {
    /// The version that serves. A change that ended well makes its target
    /// live, and a failed one leaves the version before it.
    pub fn live(&self, now: i64) -> Option<i64> {
        if self.change.status(now) == "READY" {
            Some(self.target)
        } else {
            self.live
        }
    }
}

const RUNTIME: &str = "r.id, r.name, r.seq, r.latest, r.created_ms, r.identity_arn";
// Versions from before agents ran have no row for their code.
const VERSION: &str = "v.version, v.config, v.pending, v.changed_ms, coalesce((SELECT c.problem FROM aws_agentcore_code c WHERE c.region=v.region AND c.runtime=v.runtime AND c.version=v.version),'')";
const ENDPOINT: &str = "e.name, e.id, e.seq, e.description, e.target, e.live, e.pending, e.changed_ms, e.created_ms, coalesce((SELECT c.problem FROM aws_agentcore_code c WHERE c.region=e.region AND c.runtime=e.runtime AND c.version=e.target),'')";

fn to_runtime(row: &rusqlite::Row<'_>) -> rusqlite::Result<Runtime> {
    Ok(Runtime {
        id: row.get(0)?,
        name: row.get(1)?,
        seq: row.get(2)?,
        latest: row.get(3)?,
        created: row.get(4)?,
        identity: row.get(5)?,
    })
}

/// A version from the columns after the first ones, its configuration as text.
fn to_version(row: &rusqlite::Row<'_>, first: usize) -> rusqlite::Result<(Version, String)> {
    let version = Version {
        number: row.get(first)?,
        change: Change {
            pending: row.get(first + 2)?,
            at: row.get(first + 3)?,
            problem: row.get(first + 4)?,
        },
        config: Fields::new(),
    };
    Ok((version, row.get(first + 1)?))
}

fn configured((mut version, config): (Version, String)) -> Result<Version> {
    version.config = raw::json_object(config.as_bytes()).map_err(|_| internal())?;
    Ok(version)
}

fn to_endpoint(row: &rusqlite::Row<'_>) -> rusqlite::Result<Endpoint> {
    Ok(Endpoint {
        name: row.get(0)?,
        id: row.get(1)?,
        seq: row.get(2)?,
        description: row.get(3)?,
        target: row.get(4)?,
        live: row.get(5)?,
        change: Change {
            pending: row.get(6)?,
            at: row.get(7)?,
            problem: row.get(9)?,
        },
        created: row.get(8)?,
    })
}

pub fn runtime(db: &Connection, region: &str, id: &str) -> Result<Runtime> {
    db.query_row(
        &format!("SELECT {RUNTIME} FROM aws_agentcore_runtimes r WHERE r.region=? AND r.id=?"),
        [region, id],
        to_runtime,
    )
    .optional()?
    .ok_or_else(|| {
        not_found(format!(
            "No agent runtime with the ID {id} exists in this Region."
        ))
        .into()
    })
}

pub fn version(db: &Connection, region: &str, id: &str, number: i64) -> Result<Version> {
    let found = db
        .query_row(
            &format!("SELECT {VERSION} FROM aws_agentcore_versions v WHERE v.region=? AND v.runtime=? AND v.version=?"),
            params![region, id, number],
            |row| to_version(row, 0),
        )
        .optional()?;
    configured(
        found
            .ok_or_else(|| not_found(format!("The agent runtime {id} has no version {number}.")))?,
    )
}

pub fn endpoint(db: &Connection, region: &str, runtime: &str, name: &str) -> Result<Endpoint> {
    db.query_row(
        &format!("SELECT {ENDPOINT} FROM aws_agentcore_endpoints e WHERE e.region=? AND e.runtime=? AND e.name=?"),
        [region, runtime, name],
        to_endpoint,
    )
    .optional()?
    .ok_or_else(|| {
        not_found(format!(
            "The agent runtime {runtime} has no endpoint named {name}."
        ))
        .into()
    })
}

pub fn endpoint_names(db: &Connection, region: &str, runtime: &str) -> Result<Vec<String>> {
    Ok(db
        .prepare(
            "SELECT name FROM aws_agentcore_endpoints WHERE region=? AND runtime=? ORDER BY name",
        )?
        .query_map([region, runtime], |row| row.get(0))?
        .collect::<rusqlite::Result<_>>()?)
}

/// The runtimes after a place, oldest first, each with its latest version.
pub fn runtimes(
    db: &Connection,
    region: &str,
    after: i64,
    rows: i64,
) -> Result<Vec<(Runtime, Version)>> {
    with_versions(
        db,
        "v.version=r.latest WHERE r.region=? AND r.seq>? ORDER BY r.seq",
        params![region, after, rows],
    )
}

/// The versions of a runtime before a number, newest first.
pub fn versions(
    db: &Connection,
    (region, id): (&str, &str),
    before: i64,
    rows: i64,
) -> Result<Vec<(Runtime, Version)>> {
    with_versions(
        db,
        "true WHERE r.region=? AND r.id=? AND v.version<? ORDER BY v.version DESC",
        params![region, id, before, rows],
    )
}

fn with_versions(
    db: &Connection,
    rest: &str,
    values: &[&dyn rusqlite::ToSql],
) -> Result<Vec<(Runtime, Version)>> {
    db.prepare(&format!(
        "SELECT {RUNTIME}, {VERSION} FROM aws_agentcore_runtimes r JOIN aws_agentcore_versions v ON v.region=r.region AND v.runtime=r.id AND {rest} LIMIT ?"
    ))?
    .query_map(values, |row| Ok((to_runtime(row)?, to_version(row, 6)?)))?
    .map(|row| {
        let (runtime, version) = row?;
        Ok((runtime, configured(version)?))
    })
    .collect()
}

pub fn endpoints(
    db: &Connection,
    (region, runtime): (&str, &str),
    after: i64,
    rows: i64,
) -> Result<Vec<Endpoint>> {
    Ok(db
        .prepare(&format!("SELECT {ENDPOINT} FROM aws_agentcore_endpoints e WHERE e.region=? AND e.runtime=? AND e.seq>? ORDER BY e.seq LIMIT ?"))?
        .query_map(params![region, runtime, after, rows], to_endpoint)?
        .collect::<rusqlite::Result<_>>()?)
}
