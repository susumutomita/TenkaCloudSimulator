//! Objects for the other services of the project, which read a deployment or
//! their input from a bucket. This is not a path of the API: the caller has
//! checked who asks.
use crate::{PROJECT, moment};
use base64::{Engine, engine::general_purpose::STANDARD};
use rusqlite::{Connection, OptionalExtension, params};
use tenka_sim_rules::gcp::ENVIRONMENT as ENV;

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
