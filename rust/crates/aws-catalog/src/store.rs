//! Catalog operations use the existing provider connection and schema.
//! The caller owns the transaction spanning authorization and persistence.
pub mod page;
pub mod read;
pub mod replay;
pub mod write;
use crate::{
    raw::{Fault, Raw, encode},
    value::Canonical,
};
use sha2::{Digest, Sha256};
use std::collections::BTreeMap;

pub(crate) const COLUMNS: &str =
    "service, region, kind, parent, id, name, arn, document, tags, seq, generation";
#[derive(Clone, Default, Debug, PartialEq)]
pub struct Row {
    pub service: String,
    pub region: String,
    pub kind: String,
    pub parent: String,
    pub id: String,
    pub name: String,
    pub arn: String,
    pub document: BTreeMap<String, Raw>,
    pub tags: BTreeMap<String, String>,
    pub seq: i64,
    pub generation: i64,
}
#[derive(Debug)]
pub enum Error {
    Database(rusqlite::Error),
    Fault(Fault),
    Modeled(Fault, &'static str),
    Stale,
    Invalid(&'static str),
    UnknownColumn(String),
}
pub type Result<T> = std::result::Result<T, Error>;
impl From<rusqlite::Error> for Error {
    fn from(e: rusqlite::Error) -> Self {
        Self::Database(e)
    }
}
impl From<Fault> for Error {
    fn from(e: Fault) -> Self {
        Self::Fault(e)
    }
}
impl std::fmt::Display for Error {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Database(e) => write!(f, "{e}"),
            Self::Fault(e) | Self::Modeled(e, _) => write!(f, "{e}"),
            Self::Invalid(s) => f.write_str(s),
            Self::Stale => f.write_str("catalog write did not affect exactly one resource"),
            Self::UnknownColumn(s) => write!(f, "unknown lookup column {s}"),
        }
    }
}
impl std::error::Error for Error {}

pub fn fingerprint(
    input: &BTreeMap<String, Canonical>,
    skip: &[&str],
) -> std::result::Result<String, Fault> {
    let fields = input
        .iter()
        .filter(|(k, _)| !skip.contains(&k.as_str()))
        .map(|(k, v)| Ok((k.clone(), v.stored()?)))
        .collect::<std::result::Result<BTreeMap<_, _>, Fault>>()?;
    digest(&Raw::Object(fields))
}
/// The fingerprint of stored JSON.
pub fn digest(value: &Raw) -> std::result::Result<String, Fault> {
    use std::fmt::Write;
    let mut out = String::with_capacity(64);
    for b in Sha256::digest(encode(value)?) {
        write!(out, "{b:02x}").unwrap();
    }
    Ok(out)
}
#[cfg(test)]
pub(crate) mod testing {
    pub fn db() -> rusqlite::Connection {
        let db = rusqlite::Connection::open_in_memory().unwrap();
        db.execute_batch(include_str!("../../../generated/schema/default.sql"))
            .unwrap();
        db.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])
            .unwrap();
        db
    }
}
