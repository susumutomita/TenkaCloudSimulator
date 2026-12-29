use crate::{
    dispatch::Fields,
    model::Model,
    raw::{Raw, json_object},
    value::decode,
    wire::unique_group_json,
};
use anyhow::{Result, anyhow, bail, ensure};
use std::collections::BTreeSet;

pub const FILE_LIMIT: u64 = 1 << 20;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FileInfo {
    Regular(u64),
    Other,
}

/// The host must inspect the path itself without following symlinks.
/// I/O errors include the operation and path, as for Go's os.PathError.
pub trait FileSource {
    fn lstat(&self, path: &str) -> Result<FileInfo>;
    fn read(&self, path: &str) -> Result<Vec<u8>>;
}

pub fn read_file(source: &dyn FileSource, what: &str, path: &str, limit: u64) -> Result<Vec<u8>> {
    let io = |err: anyhow::Error| anyhow!("{what}: {err}");
    let FileInfo::Regular(size) = source.lstat(path).map_err(io)? else {
        bail!("{what} must be a regular file, not a link or device");
    };
    ensure!(size <= limit, "{what} is larger than {limit} bytes");
    source.read(path).map_err(io)
}

pub fn read_document(source: &dyn FileSource, what: &str, path: &str) -> Result<Fields> {
    document(what, &read_file(source, what, path, FILE_LIMIT)?)
}

pub fn document(what: &str, data: &[u8]) -> Result<Fields> {
    if let Ok(object) = json_object(data)
        && unique_group_json(data)
    {
        return Ok(object);
    }
    bail!("{what} must hold exactly one JSON object, and no object may repeat a member")
}

/// Consume one top-level list so the caller can reject unrecognized lists
/// after processing all the declared shapes. Canonicalize before checking
/// duplicates, e.g. a numeric identifier and its accepted wire spelling.
pub fn records(
    model: &Model,
    document: &mut Fields,
    list: &str,
    shape: &str,
    members: &[&str],
) -> Result<Vec<Fields>> {
    let Some(raw) = document.remove(list) else {
        return Ok(vec![]);
    };
    let Raw::Array(items) = raw else {
        bail!("{list} must be a list")
    };
    let Some(&first) = members.first() else {
        bail!("missing operator identity member")
    };
    let mut seen = BTreeSet::new();
    let mut rows = Vec::with_capacity(items.len());
    for (i, item) in items.iter().enumerate() {
        let at = format!("{list}[{i}]");
        let decoded = decode(model, shape, item, &at, &Default::default()).map_err(|e| e.fault)?;
        let Raw::Object(record) = decoded.stored()? else {
            bail!("Expected an object for {at}.")
        };
        ensure!(
            members.len() == record.len() && members.iter().all(|&k| record.contains_key(k)),
            "{at} must have exactly the members [{}]",
            members.join(" ")
        );
        let id = match &record[first] {
            Raw::String(s) | Raw::Number(s) => s.clone(),
            Raw::Bool(b) => b.to_string(),
            _ => bail!("{at} identifier must be a scalar"),
        };
        ensure!(seen.insert(id.clone()), "{at}: {id} is listed twice");
        rows.push(record);
    }
    Ok(rows)
}
