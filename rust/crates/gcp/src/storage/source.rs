//! The objects of this project for the other local services: a job reads its
//! input, a deployment copies its source, and both write their results. These
//! functions are not a path of the JSON API. They take part in the transaction
//! of the caller, and a bucket of another project is a bucket that is not there.
use super::{Payload, Query, digests, write_object};
use crate::{PROJECT, front, moment};
use base64::{Engine, engine::general_purpose::STANDARD};
use rusqlite::{OptionalExtension, Transaction};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::{
    ENVIRONMENT as ENV,
    storage::{OBJECT_BYTES, object_name},
};

/// Why an object was not read or written.
#[derive(Debug)]
pub enum Trouble {
    NoBucket,
    NoObject,
    /// The object has more bytes than the caller takes.
    TooLarge,
    /// Cloud Storage has no room for the object, or its name is invalid.
    Refused,
    State(String),
}
impl From<rusqlite::Error> for Trouble {
    fn from(error: rusqlite::Error) -> Self {
        Self::State(error.to_string())
    }
}
/// For a caller to whom every trouble is a failure of the state.
impl From<Trouble> for front::Fault {
    fn from(trouble: Trouble) -> Self {
        Self::Internal(match trouble {
            Trouble::State(text) => text,
            other => format!("Cloud Storage: {other:?}"),
        })
    }
}

/// An object with what the XML API of Cloud Storage says of it.
pub struct Object {
    pub data: Vec<u8>,
    pub content_type: String,
    /// The MD5 of the data in hexadecimal digits.
    pub etag: String,
    /// In nanoseconds since 1970.
    pub updated: i128,
    pub generation: i64,
}

/// Reads an object of at most limit bytes.
pub fn read_object(
    tx: &Transaction<'_>,
    bucket: &str,
    name: &str,
    limit: usize,
) -> Result<Object, Trouble> {
    let from = "FROM gcp_storage_buckets b JOIN gcp_storage_objects o
         ON o.environment=b.environment AND o.bucket=b.name
         WHERE b.environment=? AND b.name=? AND b.project=? AND o.name=?";
    let key = [ENV, bucket, PROJECT.get(), name];
    let size: i64 = tx
        .query_row(&format!("SELECT length(o.data) {from}"), key, |r| r.get(0))
        .optional()?
        .ok_or(Trouble::NoObject)?;
    if usize::try_from(size).is_ok_and(|size| size > limit) {
        return Err(Trouble::TooLarge);
    }
    let (data, content_type, md5, updated, generation) = tx.query_row(
        &format!("SELECT o.data,o.content_type,o.md5,o.updated,o.generation {from}"),
        key,
        |r| {
            let (md5, updated): (String, String) = (r.get(2)?, r.get(3)?);
            Ok((r.get(0)?, r.get(1)?, md5, updated, r.get(4)?))
        },
    )?;
    let digest = STANDARD.decode(md5);
    let digest = digest.map_err(|e| Trouble::State(e.to_string()))?;
    Ok(Object {
        data,
        content_type,
        etag: digest.iter().map(|b| format!("{b:02x}")).collect(),
        updated: moment::parse(&updated)
            .ok_or_else(|| Trouble::State("an object has a damaged time".into()))?,
        generation,
    })
}

/// The bucket of the project, or the trouble that there is none.
fn owned(tx: &Transaction<'_>, bucket: &str) -> Result<(), Trouble> {
    let found: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_storage_buckets WHERE environment=? AND name=? AND project=?)",
        [ENV, bucket, PROJECT.get()],
        |r| r.get(0),
    )?;
    if found {
        Ok(())
    } else {
        Err(Trouble::NoBucket)
    }
}

/// The names and the sizes of the objects whose names begin with prefix, in
/// the order of the names.
pub fn list_objects(
    tx: &Transaction<'_>,
    bucket: &str,
    prefix: &str,
) -> Result<Vec<(String, i64)>, Trouble> {
    owned(tx, bucket)?;
    let mut statement = tx.prepare(
        "SELECT name,length(data) FROM gcp_storage_objects
         WHERE environment=? AND bucket=? AND name>=? ORDER BY name",
    )?;
    let mut rows = statement.query([ENV, bucket, prefix])?;
    let mut objects = Vec::new();
    while let Some(row) = rows.next()? {
        let name: String = row.get(0)?;
        if !name.starts_with(prefix) {
            break;
        }
        objects.push((name, row.get(1)?));
    }
    Ok(objects)
}

/// Stores a text within the limits of Cloud Storage, in place of an object of
/// the same name. The caller must not commit after a trouble.
pub fn write_text(
    tx: &Transaction<'_>,
    host: &dyn Host,
    bucket: &str,
    name: &str,
    text: &[u8],
) -> Result<(), Trouble> {
    owned(tx, bucket)?;
    if !object_name(name) || text.len() > OBJECT_BYTES {
        return Err(Trouble::Refused);
    }
    let (crc, md) = digests(text);
    let payload = Payload {
        bytes: text,
        content: "text/plain",
        metadata: "{}",
        crc: &crc,
        md: &md,
    };
    match write_object(tx, host, &Query::default(), bucket, name, payload) {
        Ok(_) => Ok(()),
        Err(super::Error(code, ..)) if code < 500 => Err(Trouble::Refused),
        Err(super::Error(.., text)) => Err(Trouble::State(text.into())),
    }
}
