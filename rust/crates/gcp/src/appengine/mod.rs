//! App Engine metadata in the caller's transaction. The provider supplies the
//! configured project, validated page size and decoded continuation key.
use rusqlite::{OptionalExtension, Transaction, params};
use std::collections::BTreeMap;
use tenka_sim_rules::gcp::appengine::ServingStatus;

#[derive(Debug)]
pub enum Error {
    Database(rusqlite::Error),
    NotFound(String),
}

impl From<rusqlite::Error> for Error {
    fn from(error: rusqlite::Error) -> Self {
        Self::Database(error)
    }
}

type Result<T> = std::result::Result<T, Error>;

pub struct Application {
    pub location: String,
    pub serving_status: String,
}

pub struct Service {
    pub id: String,
    pub shard_by: String,
    /// Persisted in thousandths. Convert to fractions at the wire boundary.
    pub allocations: BTreeMap<String, i64>,
}

/// BASIC view only. Never reads code, environment variables or deployment.
pub struct Version {
    pub id: String,
    pub runtime: String,
    pub serving_status: String,
    pub created: String,
    pub created_by: String,
}

pub struct Page<T> {
    pub items: Vec<T>,
    pub next_key: Option<String>,
}

pub fn application(tx: &Transaction<'_>, project: &str) -> Result<Application> {
    tx.query_row(
        "SELECT location, serving_status FROM gcp_appengine_applications WHERE project = ?",
        [project],
        |row| {
            Ok(Application {
                location: row.get(0)?,
                serving_status: row.get(1)?,
            })
        },
    )
    .optional()?
    .ok_or_else(|| {
        Error::NotFound(format!(
            "Apps instance not found: apps/{project}. Create the App Engine application first."
        ))
    })
}

/// Record Applications.UpdateApplication in the same transaction before commit.
pub fn update_application(
    tx: &Transaction<'_>,
    project: &str,
    status: ServingStatus,
    updated: &str,
) -> Result<Application> {
    let mut app = application(tx, project)?;
    app.serving_status = status.as_str().to_owned();
    tx.execute(
        "UPDATE gcp_appengine_applications SET serving_status = ?, updated = ? WHERE project = ?",
        params![app.serving_status, updated, project],
    )?;
    Ok(app)
}

fn load_service(tx: &Transaction<'_>, project: &str, id: &str) -> Result<Service> {
    let shard_by = tx
        .query_row(
            "SELECT shard_by FROM gcp_appengine_services WHERE project = ? AND id = ?",
            [project, id],
            |row| row.get(0),
        )
        .optional()?
        .ok_or_else(|| Error::NotFound(format!("Service {id} was not found in apps/{project}.")))?;
    let mut stmt = tx.prepare(
        "SELECT version, share FROM gcp_appengine_allocations WHERE project = ? AND service = ?",
    )?;
    let allocations = stmt
        .query_map([project, id], |row| Ok((row.get(0)?, row.get(1)?)))?
        .collect::<rusqlite::Result<_>>()?;
    Ok(Service {
        id: id.to_owned(),
        shard_by,
        allocations,
    })
}

pub fn service(tx: &Transaction<'_>, project: &str, id: &str) -> Result<Service> {
    application(tx, project)?;
    load_service(tx, project, id)
}

// Bind the validated page and one lookahead row as a SQLite INTEGER.
fn page_limit(size: usize) -> Result<i64> {
    match size {
        1..=1000 => Ok(size as i64 + 1),
        _ => Err(rusqlite::Error::InvalidQuery.into()),
    }
}

fn page<T>(mut items: Vec<T>, size: usize, id: fn(&T) -> &str) -> Page<T> {
    let next_key = if items.len() > size {
        items.truncate(size);
        items.last().map(|item| id(item).to_owned())
    } else {
        None
    };
    Page { items, next_key }
}

pub fn services(
    tx: &Transaction<'_>,
    project: &str,
    after: &[u8],
    size: usize,
) -> Result<Page<Service>> {
    application(tx, project)?;
    let mut stmt = tx.prepare(
        "SELECT id FROM gcp_appengine_services
         WHERE project = ? AND id > CAST(? AS TEXT) ORDER BY id LIMIT ?",
    )?;
    let ids = stmt
        .query_map(params![project, after, page_limit(size)?], |row| {
            row.get::<_, String>(0)
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let ids = page(ids, size, String::as_str);
    let items = ids
        .items
        .iter()
        .map(|id| load_service(tx, project, id))
        .collect::<Result<_>>()?;
    Ok(Page {
        items,
        next_key: ids.next_key,
    })
}

fn read_version(row: &rusqlite::Row<'_>) -> rusqlite::Result<Version> {
    Ok(Version {
        id: row.get(0)?,
        runtime: row.get(1)?,
        serving_status: row.get(2)?,
        created: row.get(3)?,
        created_by: row.get(4)?,
    })
}

pub fn version(
    tx: &Transaction<'_>,
    project: &str,
    service: &str,
    id: &str,
) -> Result<(Application, Version)> {
    let app = application(tx, project)?;
    load_service(tx, project, service)?;
    let version = tx
        .query_row(
            "SELECT id, runtime, serving_status, created, created_by FROM gcp_appengine_versions
             WHERE project = ? AND service = ? AND id = ?",
            [project, service, id],
            read_version,
        )
        .optional()?
        .ok_or_else(|| {
            Error::NotFound(format!(
                "Version {id} was not found in apps/{project}/services/{service}."
            ))
        })?;
    Ok((app, version))
}

pub fn versions(
    tx: &Transaction<'_>,
    project: &str,
    service: &str,
    after: &[u8],
    size: usize,
) -> Result<(Application, Page<Version>)> {
    let app = application(tx, project)?;
    load_service(tx, project, service)?;
    let mut stmt = tx.prepare(
        "SELECT id, runtime, serving_status, created, created_by FROM gcp_appengine_versions
         WHERE project = ? AND service = ? AND id > CAST(? AS TEXT) ORDER BY id LIMIT ?",
    )?;
    let items = stmt
        .query_map(
            params![project, service, after, page_limit(size)?],
            read_version,
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    Ok((app, page(items, size, |v| &v.id)))
}
