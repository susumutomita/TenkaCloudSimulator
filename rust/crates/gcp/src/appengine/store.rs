//! The state of the one application of the project.
use crate::PROJECT;
use crate::front::{Result, missing};
use rusqlite::{Connection, OptionalExtension, params};
use std::collections::BTreeMap;
use tenka_sim_rules::gcp::appengine::{firewall::Rule, traffic::Shares};

pub struct Application {
    pub location: String,
    pub serving_status: String,
}

pub struct Service {
    pub id: String,
    pub shard_by: String,
    pub shares: Shares,
}

pub struct Version {
    pub service: String,
    pub id: String,
    pub runtime: String,
    pub serving_status: String,
    pub environment: BTreeMap<String, String>,
    pub code: Vec<u8>,
}

pub fn application(db: &Connection) -> Result<Application> {
    db.query_row(
        "SELECT location, serving_status FROM gcp_appengine_applications WHERE project=?",
        [PROJECT.get()],
        |row| {
            Ok(Application {
                location: row.get(0)?,
                serving_status: row.get(1)?,
            })
        },
    )
    .optional()?
    .ok_or_else(|| {
        missing(format!(
            "Apps instance not found: apps/{PROJECT}. Create the App Engine application first."
        ))
    })
}

pub fn service(db: &Connection, id: &str) -> Result<Service> {
    let shard_by = db
        .query_row(
            "SELECT shard_by FROM gcp_appengine_services WHERE project=? AND id=?",
            params![PROJECT, id],
            |row| row.get(0),
        )
        .optional()?
        .ok_or_else(|| missing(format!("Service {id} was not found in apps/{PROJECT}.")))?;
    let shares = db
        .prepare_cached(
            "SELECT version, share FROM gcp_appengine_allocations WHERE project=? AND service=?",
        )?
        .query_map(params![PROJECT, id], |row| Ok((row.get(0)?, row.get(1)?)))?
        .collect::<rusqlite::Result<_>>()?;
    Ok(Service {
        id: id.into(),
        shard_by,
        shares,
    })
}

const VERSION: &str = "SELECT service, id, runtime, serving_status, env_variables, code FROM gcp_appengine_versions WHERE project=? AND service=?";

fn read(row: &rusqlite::Row<'_>) -> rusqlite::Result<(Version, String)> {
    let version = Version {
        service: row.get(0)?,
        id: row.get(1)?,
        runtime: row.get(2)?,
        serving_status: row.get(3)?,
        environment: BTreeMap::new(),
        code: row.get(5)?,
    };
    Ok((version, row.get(4)?))
}

fn complete((mut version, environment): (Version, String)) -> Result<Version> {
    version.environment = serde_json::from_str(&environment)?;
    Ok(version)
}

pub fn version(db: &Connection, service: &str, id: &str) -> Result<Version> {
    db.query_row(
        &format!("{VERSION} AND id=?"),
        params![PROJECT, service, id],
        read,
    )
    .optional()?
    .ok_or_else(|| {
        missing(format!(
            "Version {id} was not found in apps/{PROJECT}/services/{service}."
        ))
    })
    .and_then(complete)
}

pub fn rules(db: &Connection) -> Result<Vec<Rule>> {
    Ok(db
        .prepare_cached("SELECT priority, action, source_range, description FROM gcp_appengine_firewall WHERE project=? ORDER BY priority")?
        .query_map([PROJECT.get()], |row| {
            Ok(Rule {
                priority: row.get(0)?,
                action: row.get(1)?,
                source_range: row.get(2)?,
                description: row.get(3)?,
            })
        })?
        .collect::<rusqlite::Result<_>>()?)
}
