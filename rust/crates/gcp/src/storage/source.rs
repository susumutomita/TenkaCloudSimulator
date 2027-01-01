//! Objects for the other services of the project, which read a deployment or
//! their input from a bucket and write their output to one. This is not a path
//! of the API: the caller has checked who asks. A bucket of another project
//! reads as missing.
use super::{Call, Fault, OWNER, objects};
use crate::{PROJECT, moment};
use base64::{Engine, engine::general_purpose::STANDARD};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::{ENVIRONMENT as ENV, storage::Condition};

/// Why an object was not read.
#[derive(Debug)]
pub enum Unread {
    /// No such object, or its bucket belongs to another project.
    Missing,
    TooLarge,
    State(String),
}

impl From<rusqlite::Error> for Unread {
    fn from(error: rusqlite::Error) -> Self {
        Self::State(error.to_string())
    }
}

/// An object with what the XML API of Cloud Storage says of it.
#[derive(Debug)]
pub struct Served {
    pub data: Vec<u8>,
    pub content_type: String,
    /// The MD5 of the data in hexadecimal digits.
    pub etag: String,
    /// Nanoseconds since 1970.
    pub updated: i128,
    pub generation: i64,
}

/// The bytes of an object of the project, at most limit of them.
pub fn read_project_object(
    db: &Connection,
    bucket: &str,
    object: &str,
    limit: usize,
) -> Result<Vec<u8>, Unread> {
    Ok(serve_project_object(db, bucket, object, limit)?.data)
}

pub fn serve_project_object(
    db: &Connection,
    bucket: &str,
    object: &str,
    limit: usize,
) -> Result<Served, Unread> {
    // The size comes first: nothing reads the bytes of an object that is too large.
    let size: i64 = db
        .query_row(
            "SELECT length(o.data) FROM gcp_storage_buckets b
             JOIN gcp_storage_objects o ON o.environment=b.environment AND o.bucket=b.name
             WHERE b.environment=? AND b.name=? AND b.project=? AND o.name=?",
            params![ENV, bucket, PROJECT, object],
            |r| r.get(0),
        )
        .optional()?
        .ok_or(Unread::Missing)?;
    if !usize::try_from(size).is_ok_and(|size| size <= limit) {
        return Err(Unread::TooLarge);
    }
    let (data, content_type, md5, updated, generation) = db.query_row(
        "SELECT data,content_type,md5,updated,generation FROM gcp_storage_objects
         WHERE environment=? AND bucket=? AND name=?",
        [ENV, bucket, object],
        |r| {
            Ok((
                r.get(0)?,
                r.get(1)?,
                r.get::<_, String>(2)?,
                r.get::<_, String>(3)?,
                r.get(4)?,
            ))
        },
    )?;
    let digest = STANDARD
        .decode(md5)
        .map_err(|e| Unread::State(e.to_string()))?;
    Ok(Served {
        data,
        content_type,
        etag: digest.iter().map(|b| format!("{b:02x}")).collect(),
        updated: moment::parse(&updated)
            .ok_or_else(|| Unread::State("a stored time is damaged".into()))?,
        generation,
    })
}

fn has_bucket(db: &Connection, bucket: &str) -> rusqlite::Result<bool> {
    db.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_storage_buckets WHERE environment=? AND name=? AND project=?)",
        [ENV, bucket, PROJECT.get()],
        |r| r.get(0),
    )
}

/// The names and the sizes of the objects whose names begin with a prefix, in
/// the order of their names.
pub fn list_project_objects(
    db: &Connection,
    bucket: &str,
    prefix: &str,
) -> Result<Vec<(String, i64)>, Unread> {
    if !has_bucket(db, bucket)? {
        return Err(Unread::Missing);
    }
    let mut statement = db.prepare(
        "SELECT name,length(data) FROM gcp_storage_objects
         WHERE environment=? AND bucket=? AND name>=? ORDER BY name",
    )?;
    let mut rows = statement.query([ENV, bucket, prefix])?;
    let mut found = vec![];
    while let Some(row) = rows.next()? {
        let name: String = row.get(0)?;
        if !name.starts_with(prefix) {
            break;
        }
        found.push((name, row.get(1)?));
    }
    Ok(found)
}

/// Why an object was not written.
#[derive(Debug)]
pub enum Unwritten {
    NoBucket,
    /// There is no room for the object, or its name is not valid.
    Refused,
    State(String),
}

impl From<Fault> for Unwritten {
    fn from(fault: Fault) -> Self {
        match fault {
            Fault::Refused(_) => Self::Refused,
            Fault::State(detail) => Self::State(detail),
        }
    }
}

/// Stores a text in the transaction of the caller and within the budgets of the
/// API, in the place of an object of the same name.
pub fn write_project_text(
    tx: &Transaction,
    host: &dyn Host,
    bucket: &str,
    object: &str,
    text: &[u8],
) -> Result<(), Unwritten> {
    if !has_bucket(tx, bucket).map_err(|e| Unwritten::State(e.to_string()))? {
        return Err(Unwritten::NoBucket);
    }
    let wish = objects::Wish {
        name: object.into(),
        content_type: "text/plain".into(),
        ..Default::default()
    };
    let call = Call {
        tx,
        host,
        actor: OWNER.get(),
    };
    let object = objects::Object::new(bucket, wish.checked()?, text.to_vec())?;
    call.store(object, Condition::default())?;
    Ok(())
}
