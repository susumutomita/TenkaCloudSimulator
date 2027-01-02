//! Runtime sessions. A session keeps the version that it started with, and no
//! memory: every request of it runs in a new interpreter.
use super::{config, quota, state::Version};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use tenka_sim_aws_catalog::{
    attach::{self, internal},
    references::Result,
    store::write,
};

/// The sessions that AWS lets an account have in a Region.
fn most(region: &str) -> i64 {
    match region {
        "us-east-1" | "us-west-2" => 5000,
        _ => 2500,
    }
}

/// A session by the names that the caller uses.
pub struct Place<'a> {
    pub region: &'a str,
    pub runtime: &'a str,
    pub endpoint: &'a str,
    pub id: &'a str,
}

/// A session that has not ended. Its generation tells it from a later session
/// with the same names.
pub struct Session {
    pub generation: String,
    pub version: i64,
    pub ends: i64,
}

pub fn find(db: &Connection, place: &Place<'_>, now: i64) -> Result<Option<Session>> {
    let found = db
        .query_row(
            "SELECT generation, version, ends_ms FROM aws_agentcore_sessions WHERE region=? AND runtime=? AND endpoint=? AND id=? AND until_ms>?",
            params![place.region, place.runtime, place.endpoint, place.id, now],
            |row| {
                Ok(Session {
                    generation: row.get(0)?,
                    version: row.get(1)?,
                    ends: row.get(2)?,
                })
            },
        )
        .optional()?;
    Ok(found)
}

/// Continue a session, or start it as the given generation.
pub fn open(
    tx: &Transaction<'_>,
    place: &Place<'_>,
    version: &Version,
    generation: String,
    now: i64,
) -> Result<Session> {
    if let Some(session) = find(tx, place, now)? {
        if session.version != version.number {
            return Err(attach::fault(
                "limit",
                "ThrottlingException",
                "The session was started by another request with another version. Retry.",
            )
            .into());
        }
        if !used(tx, &session.generation, false, now)? {
            return Err(internal().into());
        }
        return Ok(session);
    }
    tx.execute(
        "DELETE FROM aws_agentcore_sessions WHERE until_ms<=?",
        [now],
    )?;
    let active: i64 = tx.query_row(
        "SELECT count(*) FROM aws_agentcore_sessions WHERE region=?",
        [place.region],
        |row| row.get(0),
    )?;
    let most = most(place.region);
    if active >= most {
        return Err(quota(format!("An account has at most {most} active sessions in this Region (the default AgentCore quota).")).into());
    }
    let (idle, life) = config::lifetime(&version.config).ok_or_else(internal)?;
    let (idle, ends) = (idle * 1000, now + life * 1000);
    write::exactly_one(tx.execute(
        "INSERT INTO aws_agentcore_sessions(region, runtime, endpoint, id, version, generation, idle_ms, until_ms, ends_ms) VALUES(?,?,?,?,?,?,?,?,?)",
        params![
            place.region,
            place.runtime,
            place.endpoint,
            place.id,
            version.number,
            generation,
            idle,
            ends.min(now + idle),
            ends
        ],
    ))?;
    Ok(Session {
        generation,
        version: version.number,
        ends,
    })
}

/// Start the idle time of a session again. A busy agent keeps its session to
/// the end of its lifetime. False when the session is over.
pub fn used(tx: &Transaction<'_>, generation: &str, busy: bool, now: i64) -> Result<bool> {
    let changed = tx.execute(
        "UPDATE aws_agentcore_sessions SET until_ms=CASE WHEN ? THEN ends_ms ELSE min(?+idle_ms, ends_ms) END WHERE generation=?",
        params![busy, now, generation],
    )?;
    Ok(changed == 1)
}

pub fn end(tx: &Transaction<'_>, generation: &str) -> Result<()> {
    write::exactly_one(tx.execute(
        "DELETE FROM aws_agentcore_sessions WHERE generation=?",
        [generation],
    ))?;
    Ok(())
}
