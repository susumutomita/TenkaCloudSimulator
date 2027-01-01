//! The current version of each resource, as it is served. A deleted resource
//! keeps its row without a body: its id is remembered, and its versions
//! continue when it is created again.
use super::{Fail, Fields, Refusal, invalid, resource::STORED_BYTES};
use http::StatusCode;
use rusqlite::{Connection, OptionalExtension, params};
use tenka_sim_aws_catalog::{
    attach::internal,
    raw::{Raw, encode_text},
};
use time::OffsetDateTime;

/// The resource ids of one data store, deleted ones included, and the
/// resources that one import job reads.
pub const RESOURCES: usize = 1000;

pub struct Key<'a> {
    pub datastore: &'a str,
    pub kind: &'a str,
    pub id: &'a str,
}

/// Version 0 was never used, and a deleted resource has no body.
#[derive(Default)]
pub struct Stored {
    pub version: i64,
    pub body: Option<String>,
}

pub fn full() -> Refusal {
    invalid(
        "too-costly",
        format!(
            "The simulator keeps at most {RESOURCES} resource ids per data store, deleted ones included."
        ),
    )
}

pub fn load(db: &Connection, key: &Key<'_>) -> rusqlite::Result<Stored> {
    let found = db
        .query_row(
            "SELECT version, body FROM aws_healthlake_resources WHERE datastore=? AND type=? AND id=?",
            params![key.datastore, key.kind, key.id],
            |row| {
                Ok(Stored {
                    version: row.get(0)?,
                    body: row.get(1)?,
                })
            },
        )
        .optional()?;
    Ok(found.unwrap_or_default())
}

/// The resource with the id and the metadata that the server assigns, as text.
fn versioned(
    mut resource: Fields,
    id: &str,
    version: i64,
    now: OffsetDateTime,
) -> Result<String, Fail> {
    let version = version.to_string();
    let limit = STORED_BYTES + version.len();
    let mut meta = match resource.remove("meta") {
        Some(Raw::Object(meta)) => meta,
        _ => Fields::new(),
    };
    meta.insert("versionId".into(), Raw::String(version));
    meta.insert("lastUpdated".into(), Raw::String(stamp(now)));
    resource.insert("id".into(), Raw::String(id.into()));
    resource.insert("meta".into(), Raw::Object(meta));
    let body = encode_text(&Raw::Object(resource)).map_err(|_| internal())?;
    if body.len() > limit {
        return Err(Refusal::new(
            StatusCode::PAYLOAD_TOO_LARGE,
            "too-long",
            format!(
                "The simulator keeps a resource of at most {STORED_BYTES} bytes, its id and meta included."
            ),
        )
        .into());
    }
    Ok(String::from_utf8(body).map_err(|_| internal())?)
}

fn stamp(now: OffsetDateTime) -> String {
    format!(
        "{:04}-{:02}-{:02}T{:02}:{:02}:{:02}.{:03}Z",
        now.year(),
        u8::from(now.month()),
        now.day(),
        now.hour(),
        now.minute(),
        now.second(),
        now.millisecond()
    )
}

/// Write the version after `stored`: the resource, or nothing to delete it.
pub fn write(
    db: &Connection,
    key: &Key<'_>,
    stored: &Stored,
    resource: Option<Fields>,
    now: OffsetDateTime,
) -> Result<Stored, Fail> {
    if stored.version == 0 {
        let ids: i64 = db.query_row(
            "SELECT count(*) FROM aws_healthlake_resources WHERE datastore=?",
            [key.datastore],
            |row| row.get(0),
        )?;
        if ids >= RESOURCES as i64 {
            return Err(Fail::Full);
        }
    }
    let version = stored.version + 1;
    let body = resource
        .map(|resource| versioned(resource, key.id, version, now))
        .transpose()?;
    let changed = db.execute(
        "INSERT INTO aws_healthlake_resources VALUES(?,?,?,?,?)
         ON CONFLICT(datastore, type, id) DO UPDATE SET version=excluded.version, body=excluded.body",
        params![key.datastore, key.kind, key.id, version, body],
    )?;
    if changed != 1 {
        return Err(internal().into());
    }
    Ok(Stored { version, body })
}

/// Give every current resource of a type to the function by id, until it
/// wants no other one.
pub fn each(
    db: &Connection,
    datastore: &str,
    kind: &str,
    mut take: impl FnMut(String, String) -> bool,
) -> rusqlite::Result<()> {
    let mut query = db.prepare(
        "SELECT id, body FROM aws_healthlake_resources WHERE datastore=? AND type=? AND body IS NOT NULL ORDER BY id",
    )?;
    let mut rows = query.query([datastore, kind])?;
    while let Some(row) = rows.next()? {
        if !take(row.get(0)?, row.get(1)?) {
            break;
        }
    }
    Ok(())
}
