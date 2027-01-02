//! The objects of pipeline actions in the native S3 version store. A bucket of
//! another Region counts as missing, because Regions are isolated.
use super::{
    internal,
    versions::{self, Write},
};
use md5::{Digest, Md5};
use rusqlite::{OptionalExtension, Transaction};
use tenka_sim_core::Host;
use tenka_sim_rules::buckets::{Failure, objects::valid, versions::Mode};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

#[derive(Debug, PartialEq, Eq)]
pub enum Refused {
    NoBucket,
    NoObject,
    /// The key is not one that S3 could store.
    Key,
    Full,
    Internal,
}
type Result<T> = std::result::Result<T, Refused>;

pub struct Object {
    pub data: Vec<u8>,
    pub version: String,
    pub etag: String,
    pub modified: OffsetDateTime,
}

fn lost(_: Failure) -> Refused {
    Refused::Internal
}

fn bucket(tx: &Transaction<'_>, region: &str, name: &str) -> Result<()> {
    let home: Option<String> = tx
        .query_row("SELECT region FROM buckets WHERE name=?", [name], |r| {
            r.get(0)
        })
        .optional()
        .map_err(|_| Refused::Internal)?;
    match home {
        Some(home) if home == region => Ok(()),
        _ => Err(Refused::NoBucket),
    }
}

pub fn versioned(tx: &Transaction<'_>, region: &str, name: &str) -> Result<bool> {
    bucket(tx, region, name)?;
    Ok(versions::mode(tx, name).map_err(lost)? == Mode::Enabled)
}

pub fn read(tx: &Transaction<'_>, region: &str, name: &str, key: &str) -> Result<Object> {
    bucket(tx, region, name)?;
    let version = match versions::get(tx, name, key, "") {
        Ok(version) if !version.marker => version,
        Err(error) if error.code != "NoSuchKey" => return Err(lost(error)),
        _ => return Err(Refused::NoObject),
    };
    Ok(Object {
        modified: OffsetDateTime::parse(&version.modified, &Rfc3339)
            .map_err(|_| Refused::Internal)?,
        data: version.data,
        version: version.id,
        etag: version.etag,
    })
}

pub fn write(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    name: &str,
    key: &str,
    data: &[u8],
) -> Result<()> {
    // The rule of PutObject, so S3 can read and delete every stored object.
    if !(1..=1024).contains(&key.len()) || !valid(key) {
        return Err(Refused::Key);
    }
    bucket(tx, region, name)?;
    let etag = format!("\"{:x}\"", Md5::digest(data));
    let write = Write {
        content_type: b"application/octet-stream",
        etag: &etag,
        attributes: "{}",
        data,
        ..Write::default()
    };
    // Only adapter failures (SQL, clock, entropy) carry the generic sentinel.
    match versions::put(tx, host, name, key, write) {
        Ok(_) => Ok(()),
        Err(error) if error == internal() => Err(Refused::Internal),
        Err(_) => Err(Refused::Full),
    }
}
