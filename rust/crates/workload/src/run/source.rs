//! The files of a source: a ZIP archive, or the repository that a source
//! action names.
use super::script::SOURCE;
use crate::{agent::File, front::OBJECT};
use serde::Deserialize;
use std::io::{Cursor, Read};
use tenka_sim_catalog_compute::codebuild::container::spec;
use tenka_sim_rules::aws::codebuild::source::{
    Entries, Kind, Limits, MALFORMED, MISSING, spec_file,
};
use zip::{CompressionMethod, System, ZipArchive};

pub const EXPANDED: usize = 1 << 30;
const LIMITS: Limits = Limits {
    archive: OBJECT,
    expanded: EXPANDED as u64,
    files: 1 << 16,
};

/// The flag of an entry whose name and comment are UTF-8.
const UTF8: u16 = 0x800;

/// The artifact of a source action whose format is a full clone. AWS documents
/// a JSON file that only CodeBuild reads, not its members.
#[derive(Deserialize)]
pub struct Reference {
    #[serde(rename = "ConnectionArn", default)]
    pub connection: String,
    #[serde(rename = "FullRepositoryId", default)]
    pub repository: String,
    #[serde(rename = "CommitId", default)]
    pub commit: String,
}

pub fn reference(data: &[u8]) -> Option<Reference> {
    if data.len() > 64 << 10 || !data.starts_with(b"{") {
        return None;
    }
    serde_json::from_slice::<Reference>(data)
        .ok()
        .filter(|r| !r.connection.is_empty() && !r.commit.is_empty())
}

/// The mode of an entry as io/fs reads it: the type of the file, and its
/// permissions.
fn mode(name: &str, system: System, attributes: u32) -> (Kind, u32) {
    let (kind, permissions) = match system {
        System::Unix | System::OsDarwin => {
            let mode = attributes >> 16;
            let kind = match mode & 0o170000 {
                0o040000 => Kind::Directory,
                0o010000 | 0o020000 | 0o060000 | 0o120000 | 0o140000 => Kind::Other,
                _ => Kind::File,
            };
            (kind, mode & 0o777)
        }
        // The Go reader recognizes creator 11 as NTFS.
        System::Dos | System::MVS | System::VFAT => {
            let (kind, mode) = match attributes & 0x10 {
                0 => (Kind::File, 0o666),
                _ => (Kind::Directory, 0o777),
            };
            let locked = if attributes & 1 == 0 { 0 } else { 0o222 };
            (kind, mode & !locked)
        }
        _ => (Kind::File, 0),
    };
    match kind {
        Kind::File if name.ends_with('/') => (Kind::Directory, permissions),
        _ => (kind, permissions),
    }
}

/// Whether a name or a comment says how it is encoded, as archive/zip decides
/// it. Nothing when it is not UTF-8.
fn ambiguous(text: &[u8]) -> Option<bool> {
    let text = std::str::from_utf8(text).ok()?;
    Some(text.chars().any(|c| !(' '..='}').contains(&c) || c == '\\'))
}

/// The files of an archive below the source directory, and the buildspec that
/// `buildspec` is or names.
pub fn unpack(data: &[u8], buildspec: &str) -> Result<(Vec<File>, String), &'static str> {
    if data.len() > LIMITS.archive {
        return Err(MALFORMED);
    }
    let mut archive = ZipArchive::new(Cursor::new(data)).map_err(|_| MALFORMED)?;
    if archive.is_empty() || archive.len() > LIMITS.files || archive.has_duplicate_names() {
        return Err(MALFORMED);
    }
    let named = spec_file(buildspec);
    let mut spec = named.map_or_else(|| buildspec.to_owned(), |_| String::new());
    let (mut entries, mut files) = (Entries::default(), Vec::new());
    for i in 0..archive.len() {
        let entry = archive.by_index(i).map_err(|_| MALFORMED)?;
        let raw = entry.name_raw().to_vec();
        let unclear = ambiguous(&raw)
            .zip(ambiguous(entry.comment().as_bytes()))
            .is_none_or(|(name, comment)| name || comment);
        let full = String::from_utf8(raw).map_err(|_| MALFORMED)?;
        let (kind, mut permissions) = mode(&full, entry.system(), entry.external_attributes());
        let size = entry.size();
        if unclear && entry.flags().as_u16() & UTF8 == 0
            || entry.encrypted()
            || !matches!(
                entry.compression(),
                CompressionMethod::Stored | CompressionMethod::Deflated
            )
        {
            return Err(MALFORMED);
        }
        let name = entries.admit(&full, kind, size, &LIMITS).ok_or(MALFORMED)?;
        let chosen = Some(name) == named;
        let directory = kind == Kind::Directory;
        permissions |= if directory { 0o700 } else { 0o600 };
        let mut file = File {
            path: format!("{SOURCE}/{name}"),
            mode: permissions,
            directory,
            ..File::default()
        };
        if !directory {
            if chosen && size > spec::LIMIT as u64 {
                return Err(MALFORMED);
            }
            // Reading to the end also checks the checksum.
            entry
                .take(size + 1)
                .read_to_end(&mut file.data)
                .map_err(|_| MALFORMED)?;
            if file.data.len() as u64 != size {
                return Err(MALFORMED);
            }
            if chosen {
                spec = String::from_utf8_lossy(&file.data).into_owned();
            }
        }
        files.push(file);
    }
    if entries.files.is_empty() || spec.trim().is_empty() {
        return Err(MISSING);
    }
    Ok((files, spec))
}
