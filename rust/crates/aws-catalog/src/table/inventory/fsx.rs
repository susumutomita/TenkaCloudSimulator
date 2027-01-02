//! FSx inventory filters and response-only cache metadata.
use super::{Attachment, Fields, Hook, Input, Raw, attach};
use crate::{lookup::lookup_path, value::Canonical};
use sha2::{Digest, Sha256};

type Filters = &'static [(&'static str, &'static str)];
const SNAPSHOT: Filters = &[
    ("file-system-id", "SimulatorFileSystemId"),
    ("volume-id", "VolumeId"),
];
const BACKUP: Filters = &[
    ("backup-type", "Type"),
    ("file-system-id", "FileSystem.FileSystemId"),
    ("file-system-type", "FileSystem.FileSystemType"),
    ("volume-id", "Volume.VolumeId"),
];
const ASSOCIATION: Filters = &[
    ("data-repository-type", "DataRepositoryPath"),
    ("file-cache-id", "FileCacheId"),
    ("file-system-id", "FileSystemId"),
];

pub(crate) const HOOKS: &[Attachment] = &[
    ("fsx.UpdateSnapshot.record", Hook::Stored(rename)),
    (
        "fsx.DescribeSnapshots.check",
        Hook::Check(|f| check(f, SNAPSHOT)),
    ),
    (
        "fsx.DescribeSnapshots.keep",
        Hook::Keep(|i, d| keep(i, d, SNAPSHOT)),
    ),
    (
        "fsx.DescribeBackups.check",
        Hook::Check(|f| check(f, BACKUP)),
    ),
    (
        "fsx.DescribeBackups.keep",
        Hook::Keep(|i, d| i.contains_key("BackupIds") || keep(i, d, BACKUP)),
    ),
    (
        "fsx.DescribeDataRepositoryAssociations.check",
        Hook::Check(|f| check(f, ASSOCIATION)),
    ),
    (
        "fsx.DescribeDataRepositoryAssociations.keep",
        Hook::Keep(|i, d| keep(i, d, ASSOCIATION)),
    ),
    (
        "fsx.Resources.fileCache.projectResponse",
        Hook::Document(cache),
    ),
];

fn check(input: &Fields, filters: Filters) -> attach::Checked {
    let Some(Raw::Array(items)) = input.get("Filters") else {
        return Ok(());
    };
    for item in items {
        let Raw::Object(filter) = item else {
            return Err(attach::refuse("BadRequest", "Expected a filter."));
        };
        let name = attach::text(filter, "Name");
        if !filters.iter().any(|(key, _)| *key == name) {
            let names = filters.iter().map(|p| p.0).collect::<Vec<_>>().join(", ");
            return Err(attach::refuse(
                "BadRequest",
                format!("Supported filters are {names}."),
            ));
        }
        match filter.get("Values") {
            Some(Raw::Array(values)) if !values.is_empty() => {
                if name == "data-repository-type"
                    && values
                        .iter()
                        .any(|v| !matches!(v,Raw::String(s) if matches!(s.as_str(),"S3"|"NFS")))
                {
                    return Err(attach::refuse(
                        "InvalidDataRepositoryType",
                        "data-repository-type is S3 or NFS.",
                    ));
                }
            }
            _ => {
                return Err(attach::refuse(
                    "BadRequest",
                    "A filter needs a name and at least one value.",
                ));
            }
        }
    }
    Ok(())
}

fn keep(input: &Input, doc: &Fields, filters: Filters) -> bool {
    let Some(Canonical::Array(items)) = input.get("Filters") else {
        return true;
    };
    items.iter().all(|item| {
        let Canonical::Object(f) = item else {
            return false;
        };
        let (Some(Canonical::String(name)), Some(Canonical::Array(values))) =
            (f.get("Name"), f.get("Values"))
        else {
            return false;
        };
        let Some((_, path)) = filters.iter().find(|(k, _)| *k == name) else {
            return false;
        };
        let field = lookup_path(doc, path);
        let actual = if name == "data-repository-type" {
            if matches!(field,Some(Raw::String(s)) if s.starts_with("s3://")) {
                "S3"
            } else {
                "NFS"
            }
        } else if let Some(Raw::String(s)) = field {
            s.as_str()
        } else {
            return false;
        };
        values
            .iter()
            .any(|v| matches!(v,Canonical::String(s) if s==actual))
    })
}

fn cache(doc: &mut Fields) {
    let id = attach::text(doc, "FileCacheId");
    let Some(region) = attach::text(doc, "ResourceARN").split(':').nth(3) else {
        return;
    };
    let dns = format!("{id}.fsx.{region}.amazonaws.com");
    let mount = Sha256::digest(id.as_bytes())[..8]
        .iter()
        .map(|b| char::from(b'a' + b % 26))
        .collect();
    if let Some(Raw::Object(lustre)) = doc.get_mut("LustreConfiguration") {
        lustre.insert("MountName".into(), Raw::String(mount));
        doc.insert("DNSName".into(), Raw::String(dns));
    }
}

fn rename(
    _: &mut super::Lookup,
    tx: &rusqlite::Transaction,
    row: &mut crate::store::Row,
) -> super::Result<()> {
    let name = attach::text(&row.document, "Name");
    let volume = attach::text(&row.document, "VolumeId");
    let snapshots = super::read::list_region(tx, &row.service, &row.region, "snapshot")?;
    if matches!(name, "." | "..")
        || snapshots.iter().any(|other| {
            other.id != row.id
                && attach::text(&other.document, "VolumeId") == volume
                && attach::text(&other.document, "Name") == name
        })
    {
        return Err(attach::refuse(
            "BadRequest",
            "Another snapshot of the volume has this name, or no directory can have it.",
        )
        .into());
    }
    Ok(())
}
