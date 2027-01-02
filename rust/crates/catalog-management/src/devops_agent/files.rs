//! The versions and the files of the assets. Every version has a row here, and
//! a file belongs to the versions from `first` to `last`, so that a version
//! which changes one file copies no other. Files of an asset with the same
//! content share it. All of it goes with the row of the asset.
use super::{
    conflict, invalid, json,
    types::{ASSET_BYTES, Kind},
    upload::{Change, FILE_METADATA, File, too_large},
};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    agent_records::missing,
    authorize::internal,
    dispatch::Fields,
    raw::{self, Raw},
    references::Result,
    store::write::exactly_one,
    value::Failure,
};

/// Bounds of the simulator.
const VERSIONS: i64 = 50;
const STORED_BYTES: i64 = 64 << 20;

pub(super) struct Version {
    pub number: i64,
    pub metadata: String,
    pub created: String,
}

/// The kept versions of an asset, or one of them.
pub(super) fn versions(db: &Connection, asset: &str, only: i64) -> Result<Vec<Version>> {
    let mut query = db.prepare(
        "SELECT version, metadata, created FROM aws_devops_agent_versions WHERE asset=?1 AND (?2=0 OR version=?2) ORDER BY version",
    )?;
    let versions = query
        .query_map(params![asset, only], |row| {
            Ok(Version {
                number: row.get(0)?,
                metadata: row.get(1)?,
                created: row.get(2)?,
            })
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    if only != 0 && versions.is_empty() {
        return Err(missing("asset version", &only.to_string()).into());
    }
    Ok(versions)
}

/// Stored metadata, which is null for a file without any.
pub(super) fn metadata(text: &str) -> Result<Fields> {
    if text == "null" {
        return Ok(Fields::new());
    }
    Ok(raw::json_object(text.as_bytes()).map_err(|_| internal())?)
}

/// The files of a version without their content.
pub(super) fn files(db: &Connection, asset: &str, version: i64) -> Result<Vec<File>> {
    let mut query = db.prepare(
        "SELECT id, path, text, size, digest, metadata, created, updated FROM aws_devops_agent_files WHERE asset=?1 AND first<=?2 AND (last IS NULL OR last>=?2) ORDER BY id",
    )?;
    let mut rows = query.query(params![asset, version])?;
    let mut files = Vec::new();
    while let Some(row) = rows.next()? {
        files.push(File {
            id: row.get(0)?,
            path: row.get(1)?,
            body: None,
            text: row.get(2)?,
            size: row.get(3)?,
            digest: row.get(4)?,
            metadata: Some(metadata(&row.get::<_, String>(5)?)?),
            created: row.get(6)?,
            updated: row.get(7)?,
        });
    }
    Ok(files)
}

pub(super) fn content(db: &Connection, asset: &str, file: &File) -> Result<Vec<u8>> {
    let body = db
        .query_row(
            "SELECT body FROM aws_devops_agent_bodies WHERE asset=? AND digest=?",
            params![asset, file.digest],
            |row| row.get(0),
        )
        .optional()?;
    Ok(body.ok_or_else(internal)?)
}

/// What a change does to the files of the version before.
pub(super) struct Edit {
    /// The IDs of the files that the next version does not have.
    ended: Vec<i64>,
    /// The new files with their metadata as text.
    added: Vec<(File, String)>,
}

pub(super) fn edit(
    held: Vec<File>,
    change: Change,
    kind: &Kind,
    now: &str,
) -> std::result::Result<Edit, Failure> {
    let (mut ended, mut added) = (Vec::new(), Vec::new());
    let mut current = BTreeMap::new();
    for file in held {
        if change.all || change.drop.as_ref() == Some(&file.path) {
            ended.push(file.id);
        } else {
            current.insert(file.path.clone(), file);
        }
    }
    if let Some(path) = change
        .drop
        .filter(|path| !path.is_empty() && ended.is_empty())
    {
        return Err(missing("file", &path));
    }
    let mut sizes = current
        .iter()
        .map(|(path, file)| (path.clone(), file.size))
        .collect::<BTreeMap<_, _>>();
    for mut file in change.files {
        file.created = now.into();
        file.updated = now.into();
        match (current.remove(&file.path), change.new) {
            (Some(_), Some(true)) => {
                return Err(conflict(format!("The file {} already exists.", file.path)));
            }
            (None, Some(false)) => return Err(missing("file", &file.path)),
            (Some(old), _) => {
                ended.push(old.id);
                file.created = old.created;
                let mut merged = old.metadata.unwrap_or_default();
                merged.extend(file.metadata.unwrap_or_default());
                file.metadata = Some(merged);
                if file.body.is_none() {
                    (file.text, file.size, file.digest) = (old.text, old.size, old.digest);
                }
            }
            (None, _) => {}
        }
        let metadata = json(&file.metadata.clone().map_or(Raw::Null, Raw::Object))?;
        if metadata.len() > FILE_METADATA {
            return Err(invalid(format!(
                "metadata must be at most {FILE_METADATA} bytes of JSON."
            )));
        }
        sizes.insert(file.path.clone(), file.size);
        added.push((file, metadata));
    }
    if sizes.is_empty() {
        return Err(invalid("An asset must keep at least one file."));
    }
    if sizes.len() > kind.files {
        return Err(invalid(format!(
            "An asset of this type has at most {} file(s).",
            kind.files
        )));
    }
    if sizes.values().sum::<i64>() > ASSET_BYTES as i64 {
        return Err(too_large(format!(
            "The files of an asset must be at most {ASSET_BYTES} bytes together."
        )));
    }
    Ok(Edit { ended, added })
}

/// Write the files of the next version, and drop the versions that are too old.
pub(super) fn write(tx: &Transaction<'_>, asset: &str, version: i64, edit: &Edit) -> Result<()> {
    for (file, metadata) in &edit.added {
        if let Some(body) = &file.body {
            tx.execute(
                "INSERT INTO aws_devops_agent_bodies VALUES(?,?,?,?) ON CONFLICT DO NOTHING",
                params![asset, file.digest, file.size, body],
            )?;
        }
        exactly_one(tx.execute(
            "INSERT INTO aws_devops_agent_files(asset, path, first, text, size, digest, metadata, created, updated) VALUES(?,?,?,?,?,?,?,?,?)",
            params![asset, file.path, version, file.text, file.size, file.digest, metadata, file.created, file.updated],
        ))?;
    }
    for id in &edit.ended {
        exactly_one(tx.execute(
            "UPDATE aws_devops_agent_files SET last=? WHERE id=?",
            params![version - 1, id],
        ))?;
    }
    for old in [
        "DELETE FROM aws_devops_agent_versions WHERE asset=? AND version<=?",
        "DELETE FROM aws_devops_agent_files WHERE asset=? AND last<=?",
    ] {
        tx.execute(old, params![asset, version - VERSIONS])?;
    }
    tx.execute(
        "DELETE FROM aws_devops_agent_bodies WHERE asset=?1 AND digest NOT IN (SELECT digest FROM aws_devops_agent_files WHERE asset=?1)",
        [asset],
    )?;
    Ok(())
}

/// Refuse a change that takes more room than the simulator gives all assets.
pub(super) fn within_budget(tx: &Transaction<'_>) -> Result<()> {
    let held: i64 = tx.query_row(
        "SELECT (SELECT coalesce(sum(size+200),0) FROM aws_devops_agent_bodies)
         +(SELECT coalesce(sum(length(CAST(metadata AS BLOB))+length(path)+300),0) FROM aws_devops_agent_files)
         +(SELECT coalesce(sum(length(CAST(metadata AS BLOB))+200),0) FROM aws_devops_agent_versions)",
        [],
        |row| row.get(0),
    )?;
    if held > STORED_BYTES {
        return Err(super::full(format!(
            "The simulator keeps at most {STORED_BYTES} bytes of asset files and versions."
        ))
        .into());
    }
    Ok(())
}
