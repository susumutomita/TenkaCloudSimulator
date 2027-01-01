//! The ZIP archive that a build reads from S3. Nothing of it touches the file
//! system of the host.
use std::io::{Cursor, Read};
use tenka_sim_rules::aws::codebuild::source::{
    Entries, Kind, Limits, MALFORMED, MISSING, spec_file,
};
use zip::{CompressionMethod, System, ZipArchive};

/// A file or a directory of an archive.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Entry {
    /// Its path without the slash of a directory.
    pub name: String,
    /// The permissions alone.
    pub mode: u32,
    pub directory: bool,
    pub data: Vec<u8>,
}

#[derive(Debug)]
pub struct Source {
    /// In the order of the archive.
    pub entries: Vec<Entry>,
    /// The buildspec that the setting is or names. It can be any bytes.
    pub spec: Vec<u8>,
}

/// The flag of an entry whose name and comment are UTF-8.
const UTF8: u16 = 0x800;

/// The type and the permissions of an entry as archive/zip of Go reads them.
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
        // Go knows number 11 as NTFS.
        System::Dos | System::MVS | System::VFAT => {
            let (kind, mode) = match attributes & 0x10 {
                0 => (Kind::File, 0o666),
                _ => (Kind::Directory, 0o777),
            };
            (kind, mode & !if attributes & 1 == 0 { 0 } else { 0o222 })
        }
        _ => (Kind::File, 0),
    };
    match kind {
        Kind::File if name.ends_with('/') => (Kind::Directory, permissions),
        _ => (kind, permissions),
    }
}

/// Whether a text must say that it is UTF-8, because other encodings of ZIP
/// archives read its bytes as something else.
fn ambiguous(text: &str) -> bool {
    text.chars()
        .any(|c| !(' '..='}').contains(&c) || matches!(c, '\\' | '\u{fffd}'))
}

/// Read every entry to its end, which checks its size and its checksum. The
/// buildspec can have at most `longest` bytes.
pub fn unpack(
    data: &[u8],
    buildspec: &str,
    limits: &Limits,
    longest: usize,
) -> Result<(Source, Entries), &'static str> {
    if data.len() > limits.archive {
        return Err(MALFORMED);
    }
    let mut archive = ZipArchive::new(Cursor::new(data)).map_err(|_| MALFORMED)?;
    // The reader keeps one of two entries with the same name.
    if archive.is_empty() || archive.len() > limits.files || archive.has_duplicate_names() {
        return Err(MALFORMED);
    }
    let named = spec_file(buildspec);
    let mut spec = named.map_or_else(|| buildspec.into(), |_| Vec::new());
    let (mut admitted, mut entries) = (Entries::default(), Vec::with_capacity(archive.len()));
    for i in 0..archive.len() {
        let entry = archive.by_index(i).map_err(|_| MALFORMED)?;
        let full = String::from_utf8(entry.name_raw().to_vec()).map_err(|_| MALFORMED)?;
        let unclear = ambiguous(&full) || ambiguous(entry.comment());
        let stored = matches!(
            entry.compression(),
            CompressionMethod::Stored | CompressionMethod::Deflated
        );
        if unclear && entry.flags().as_u16() & UTF8 == 0 || entry.encrypted() || !stored {
            return Err(MALFORMED);
        }
        let (kind, mode) = mode(&full, entry.system(), entry.external_attributes());
        let size = entry.size();
        let name = admitted
            .admit(&full, kind, size, limits)
            .ok_or(MALFORMED)?
            .to_owned();
        let chosen = Some(name.as_str()) == named;
        let mut out = Entry {
            name,
            mode,
            directory: kind == Kind::Directory,
            data: Vec::new(),
        };
        if !out.directory {
            if chosen && size > longest as u64 {
                return Err(MALFORMED);
            }
            let read = entry.take(size + 1).read_to_end(&mut out.data);
            if read.map_err(|_| MALFORMED)? as u64 != size {
                return Err(MALFORMED);
            }
            if chosen {
                spec.clone_from(&out.data);
            }
        }
        entries.push(out);
    }
    if admitted.files.is_empty() || String::from_utf8_lossy(&spec).trim().is_empty() {
        return Err(MISSING);
    }
    Ok((Source { entries, spec }, admitted))
}
