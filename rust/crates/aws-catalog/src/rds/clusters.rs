//! Evaluate transitions from persisted timestamps. Describe must never mutate storage.
use crate::{
    dispatch::Fields,
    raw::{Fault, Raw},
    references::{Error, Result},
    response::sprint,
    store::{self, Row, read},
    value::{Failure, scalar::date::iso, stamp},
};
use rusqlite::Connection;
use time::{Duration, OffsetDateTime};
mod change;
pub use change::{aurora_create, creating, updating};
#[cfg(test)]
mod tests;

const SINCE: &str = "SimulatorDocDBSince";
const STATE: &str = "SimulatorDocDBState";
const AURORA_SINCE: &str = "SimulatorAuroraSince";
const AURORA_STATE: &str = "SimulatorAuroraState";
const DELAY: Duration = Duration::seconds(3);

fn text<'a>(d: &'a Fields, key: &str) -> &'a str {
    if let Some(Raw::String(s)) = d.get(key) {
        s
    } else {
        ""
    }
}
fn printed(d: &Fields, key: &str) -> String {
    sprint(d.get(key).unwrap_or(&Raw::Null))
}
fn put(d: &mut Fields, key: &str, s: impl Into<String>) {
    d.insert(key.into(), Raw::String(s.into()));
}
pub(super) fn fail(kind: &str, code: &str, msg: impl Into<String>) -> Error {
    Failure {
        fault: Fault {
            kind: kind.into(),
            message: msg.into(),
        },
        code: Some(code.into()),
        fields: Fields::new(),
    }
    .into()
}
pub(super) fn conflict(msg: impl Into<String>) -> Error {
    fail("conflict", "InvalidDBClusterStateFault", msg)
}
pub(super) fn missing(name: &str) -> Error {
    fail(
        "notfound",
        "DBClusterNotFoundFault",
        format!("DBCluster {name} not found."),
    )
}
pub fn docdb(d: &Fields) -> &str {
    match text(d, "Engine") {
        s @ ("docdb" | "neptune") => s,
        _ => "",
    }
}
pub fn aurora(d: &Fields) -> bool {
    matches!(text(d, "Engine"), "aurora-mysql" | "aurora-postgresql")
}
pub fn tracked(d: &Fields) -> bool {
    d.contains_key(STATE)
}
pub fn aurora_tracked(d: &Fields) -> bool {
    d.contains_key(AURORA_SINCE)
}
pub fn mark(d: &mut Fields, state: &str, now: OffsetDateTime) {
    put(d, STATE, state);
    put(d, SINCE, stamp::format(now));
}
pub fn aurora_mark(d: &mut Fields, state: &str, now: OffsetDateTime) {
    put(d, AURORA_STATE, state);
    put(d, AURORA_SINCE, stamp::format(now));
}
fn parse(s: &str) -> Option<OffsetDateTime> {
    if !s.ends_with('Z')
        && !s
            .as_bytes()
            .last_chunk::<6>()
            .is_some_and(|z| matches!(z[0], b'+' | b'-') && z[3] == b':')
    {
        return None;
    }
    iso(s)
}
pub fn status(d: &Fields, now: OffsetDateTime) -> Result<String> {
    let since = parse(text(d, SINCE)).ok_or(store::Error::Invalid(
        "stored DB record has no readable transition time",
    ))?;
    let elapsed = now - since;
    let restart = DELAY + Duration::days(7);
    Ok(match text(d, STATE) {
        s @ ("creating" | "rebooting" | "starting" | "stopping") if elapsed < DELAY => s,
        "stopping" if elapsed < restart => "stopped",
        "stopping" if elapsed < restart + DELAY => "starting",
        "creating" | "rebooting" | "starting" | "stopping" => "available",
        _ => {
            return Err(
                store::Error::Invalid("stored DB record has an unreadable transition").into(),
            );
        }
    }
    .into())
}
pub fn aurora_status(d: &Fields, now: OffsetDateTime) -> Result<String> {
    let since = parse(text(d, AURORA_SINCE)).ok_or(store::Error::Invalid(
        "stored Aurora record has no readable lifecycle time",
    ))?;
    if now - since < DELAY
        && let Some(Raw::String(s)) = d.get(AURORA_STATE)
    {
        return Ok(s.clone());
    }
    Ok(if now - since < DELAY {
        "creating"
    } else {
        "available"
    }
    .into())
}
pub fn cluster(db: &Connection, region: &str, name: &str) -> Result<Option<Row>> {
    match read::find_by(db, "rds", region, "dbCluster", "", name, "name") {
        Ok(r) => Ok(Some(r)),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        Err(e) => Err(e.into()),
    }
}
pub fn members(db: &Connection, c: &Row, for_aurora: bool) -> Result<Vec<Row>> {
    Ok(read::list(db, "rds", &c.region, "dbInstance", "")?
        .into_iter()
        .filter(|r| {
            let d = &r.document;
            text(d, "DBClusterIdentifier") == c.name
                && if for_aurora {
                    aurora(d) && aurora_tracked(d)
                } else {
                    docdb(d) == docdb(&c.document)
                }
        })
        .collect())
}
fn stopped(s: &str) -> bool {
    matches!(s, "stopping" | "stopped" | "starting")
}
pub fn instance_status(db: &Connection, r: &Row, now: OffsetDateTime) -> Result<String> {
    let d = &r.document;
    if !tracked(d) {
        return Ok(printed(d, "DBInstanceStatus"));
    }
    let own = status(d, now)?;
    if let Some(c) = cluster(db, &r.region, text(d, "DBClusterIdentifier"))?
        && tracked(&c.document)
    {
        let phase = status(&c.document, now)?;
        if stopped(&phase) {
            return Ok(phase);
        }
    }
    Ok(own)
}
pub fn instance_writable(db: &Connection, r: &Row, now: OffsetDateTime, verb: &str) -> Result<()> {
    let s = instance_status(db, r, now)?;
    if stopped(&s) {
        return Err(conflict(format!(
            "The cluster of instance {} is {s}: its instances cannot be {verb}.",
            r.name
        )));
    }
    if s != "available" && verb == "modified" {
        return Err(fail(
            "conflict",
            "InvalidDBInstanceStateFault",
            format!(
                "The instance {} is {s}; it can be modified only while available.",
                r.name
            ),
        ));
    }
    Ok(())
}
pub fn available(
    db: &Connection,
    region: &str,
    name: &str,
    want: &str,
    now: OffsetDateTime,
) -> Result<Row> {
    let c = cluster(db, region, name)?.ok_or_else(|| missing(name))?;
    let s = if tracked(&c.document) {
        status(&c.document, now)?
    } else {
        printed(&c.document, "Status")
    };
    if s != want {
        return Err(conflict(format!(
            "The cluster {name} is {s}; this operation requires {want}."
        )));
    }
    Ok(c)
}
