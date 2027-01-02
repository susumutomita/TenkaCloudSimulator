//! The state of the one application of the project.
use crate::front::{Result, missing};
use crate::rest::go_json;
use crate::retention::History;
use crate::{PROJECT, jobs, message, moment};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::{collections::BTreeMap, sync::Mutex};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::{
    ENVIRONMENT,
    appengine::{firewall::Rule, traffic::Shares},
};

/// The state and what the host gives to those that change it.
#[derive(Clone, Copy)]
pub struct State<'a> {
    pub db: &'a Mutex<Connection>,
    pub host: &'a dyn Host,
}

impl State<'_> {
    pub fn read<T>(&self, work: impl FnOnce(&Connection) -> Result<T>) -> Result<T> {
        work(&*self.db.lock().map_err(|_| "the state is not available")?)
    }

    pub fn write<T>(&self, work: impl FnOnce(&Transaction<'_>) -> Result<T>) -> Result<T> {
        jobs::transact(self.db, work)
    }

    pub fn now(&self) -> String {
        let nanos = i128::from(self.host.unix_millis()) * 1_000_000;
        // Without the last three of nine decimals.
        format!("{}Z", &moment::sortable(nanos)[..26])
    }

    /// Saves the finished operation of a change and returns it. kind is the
    /// type of the response. After 1,000 operations the oldest one is lost.
    pub fn operation(
        &self,
        tx: &Transaction<'_>,
        subject: &str,
        rpc: &str,
        target: &str,
        kind: &str,
        mut response: Value,
    ) -> Result<Value> {
        let seq = next(tx)?;
        let now = self.now();
        let name = format!("apps/{PROJECT}/operations/{}", message::uuid(self.host)?);
        response["@type"] = format!("type.googleapis.com/google.{kind}").into();
        let operation = json!({"name":name,"done":true,"response":response,
            "metadata":{"@type":"type.googleapis.com/google.appengine.v1.OperationMetadataV1",
                "method":format!("google.appengine.v1.{rpc}"),"insertTime":now,"endTime":now,
                "user":subject,"target":target}});
        tx.execute(
            "INSERT INTO gcp_appengine_operations(project, id, seq, document) VALUES(?,?,?,?)",
            params![PROJECT, name, seq, go_json(&operation)?],
        )?;
        History::AppEngine.newest(tx, &PROJECT, 1000)?;
        Ok(operation)
    }
}

fn next(tx: &Transaction<'_>) -> rusqlite::Result<i64> {
    let sql = "UPDATE gcp_appengine_sequence SET next=next+1 WHERE id=1 RETURNING next-1";
    tx.query_row(sql, [], |row| row.get(0))
}

pub fn count(db: &Connection, sql: &str, with: impl rusqlite::Params) -> Result<i64> {
    Ok(db.query_row(sql, with, |row| row.get(0))?)
}

/// An object in a bucket of the project.
pub enum Source {
    Missing,
    TooLarge,
    Data(Vec<u8>),
}

pub fn source(db: &Connection, bucket: &str, object: &str, most: usize) -> Result<Source> {
    let found: Option<Option<Vec<u8>>> = db
        .query_row(
            "SELECT CASE WHEN length(o.data)<=?5 THEN o.data END
             FROM gcp_storage_buckets b
             JOIN gcp_storage_objects o ON o.environment=b.environment AND o.bucket=b.name
             WHERE b.environment=?1 AND b.project=?2 AND b.name=?3 AND o.name=?4",
            params![ENVIRONMENT, PROJECT, bucket, object, most as i64],
            |row| row.get(0),
        )
        .optional()?;
    Ok(match found {
        None => Source::Missing,
        Some(Some(data)) => Source::Data(data),
        Some(None) => Source::TooLarge,
    })
}

pub fn operations(db: &Connection, after: i64, most: i64) -> Result<Vec<(i64, Value)>> {
    db.prepare_cached(
        "SELECT seq, document FROM gcp_appengine_operations WHERE project=? AND seq>? ORDER BY seq LIMIT ?",
    )?
    .query_map(params![PROJECT, after, most], |row| Ok((row.get(0)?, row.get(1)?)))?
    .map(|row| {
        let (seq, document): (i64, String) = row?;
        Ok((seq, serde_json::from_str(&document)?))
    })
    .collect()
}

pub fn operation(db: &Connection, name: &str) -> Result<Value> {
    let document: Option<String> = db
        .query_row(
            "SELECT document FROM gcp_appengine_operations WHERE project=? AND id=?",
            params![PROJECT, name],
            |row| row.get(0),
        )
        .optional()?;
    let document = document.ok_or_else(|| {
        missing(format!(
            "Operation {name} was not found or has been pruned."
        ))
    })?;
    Ok(serde_json::from_str(&document)?)
}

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
    /// The deployment in JSON, as the API returns it.
    pub deployment: String,
    pub code: Vec<u8>,
    pub created: String,
    pub created_by: String,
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

pub fn services(db: &Connection) -> Result<Vec<Service>> {
    let ids: Vec<String> = db
        .prepare_cached("SELECT id FROM gcp_appengine_services WHERE project=? ORDER BY id")?
        .query_map([PROJECT.get()], |row| row.get(0))?
        .collect::<rusqlite::Result<_>>()?;
    ids.iter().map(|id| service(db, id)).collect()
}

/// Replaces the split of a service.
pub fn split(tx: &Transaction<'_>, service: &Service) -> Result<()> {
    let Service {
        id,
        shard_by,
        shares,
    } = service;
    tx.execute(
        "DELETE FROM gcp_appengine_allocations WHERE project=? AND service=?",
        params![PROJECT, id],
    )?;
    for (version, share) in shares {
        tx.execute(
            "INSERT INTO gcp_appengine_allocations(project, service, version, share) VALUES(?,?,?,?)",
            params![PROJECT, id, version, share],
        )?;
    }
    tx.execute(
        "UPDATE gcp_appengine_services SET shard_by=? WHERE project=? AND id=?",
        params![shard_by, PROJECT, id],
    )?;
    Ok(())
}

const VERSION: &str = "SELECT service, id, runtime, serving_status, env_variables, deployment, code, created, created_by FROM gcp_appengine_versions WHERE project=? AND service=?";

fn read(row: &rusqlite::Row<'_>) -> rusqlite::Result<(Version, String)> {
    let version = Version {
        service: row.get(0)?,
        id: row.get(1)?,
        runtime: row.get(2)?,
        serving_status: row.get(3)?,
        environment: BTreeMap::new(),
        deployment: row.get(5)?,
        code: row.get(6)?,
        created: row.get(7)?,
        created_by: row.get(8)?,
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

pub fn versions(db: &Connection, service: &str, after: &str, most: i64) -> Result<Vec<Version>> {
    db.prepare_cached(&format!("{VERSION} AND id>? ORDER BY id LIMIT ?"))?
        .query_map(params![PROJECT, service, after, most], read)?
        .map(|row| complete(row?))
        .collect()
}

pub fn add_version(tx: &Transaction<'_>, version: &Version, files: i64) -> Result<()> {
    let digest: String = Sha256::digest(&version.code)
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect();
    tx.execute(
        "INSERT INTO gcp_appengine_versions(project, service, id, runtime, serving_status,
            env_variables, deployment, code, code_sha256, files, created, created_by, seq)
         VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
        params![
            PROJECT,
            version.service,
            version.id,
            version.runtime,
            version.serving_status,
            go_json(&version.environment)?,
            version.deployment,
            version.code,
            digest,
            files,
            version.created,
            version.created_by,
            next(tx)?
        ],
    )?;
    Ok(())
}

/// The rules in the order in which they are asked.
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

pub fn add_rule(tx: &Transaction<'_>, rule: &Rule) -> Result<()> {
    tx.execute(
        "INSERT INTO gcp_appengine_firewall(project, priority, action, source_range, description) VALUES(?,?,?,?,?)",
        params![PROJECT, rule.priority, rule.action, rule.source_range, rule.description],
    )?;
    Ok(())
}
