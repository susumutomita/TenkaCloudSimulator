//! In-memory Python bundles. Archive paths are guest names only. No member
//! is extracted to the host or interpreted as a native filesystem path.
mod browser;
#[cfg(not(target_family = "wasm"))]
use crate::tree::Tree;
use anyhow::{Result, anyhow, ensure};
pub use browser::{Frame, decode, encode};
use std::{
    collections::BTreeSet,
    io::{Cursor, Read, Write},
};
use zip::{CompressionMethod, System, ZipArchive, ZipWriter, write::SimpleFileOptions};

pub mod server;
#[cfg(test)]
mod tests;

pub const VERSION: &str = "3.12.16";
pub const PROGRAM_FILE: &str = "/var/task/script.py";
pub const MAX_CODE_BYTES: usize = 256 << 10;
pub const MAX_EXPANDED_BYTES: usize = 1 << 20;
const MAX_ENTRIES: usize = 64;
const BAD_INPUT: &str = "Use a Python module.function handler and a ZIP of at most 256 KiB";
const INVALID: &str = "Invalid function ZIP";
const PATH: &str = "ZIP may contain only regular Python sources, requirements.txt, *.dist-info package metadata and directories with safe unique paths";
const LIMIT: &str = "Function ZIP exceeds 64 entries or 1 MiB expanded";
const FORMAT: &str = "zip: not a valid zip file";
const RUN_PROGRAM: &[u8] = include_bytes!("../../../../internal/workload/python/run_program.py");

#[derive(Debug)]
pub struct Package {
    pub entries: Vec<Entry>,
}
#[derive(Debug)]
pub struct Entry {
    /// Relative UTF-8 name without the trailing directory slash.
    pub name: String,
    pub content: Option<Vec<u8>>,
}
#[cfg(not(target_family = "wasm"))]
impl Package {
    pub(crate) fn tree(self) -> Tree {
        let mut tree = Tree::default();
        for entry in self.entries {
            let path = format!("var/task/{}", entry.name);
            match entry.content {
                Some(body) => tree.insert(&path, body),
                None => {
                    for (i, _) in path.match_indices('/') {
                        tree.directory(&path[..i]);
                    }
                    tree.directory(&path)
                }
            }
        }
        tree
    }
}

pub use crate::names::package_metadata;
fn module(handler: &str) -> Result<String> {
    crate::names::handler_path(handler).ok_or_else(|| anyhow!(BAD_INPUT))
}

fn archive(code: &[u8]) -> Result<ZipArchive<Cursor<&[u8]>>> {
    let zip = ZipArchive::new(Cursor::new(code)).map_err(|_| anyhow!(INVALID))?;
    // zip indexes names uniquely. Check the original central directory count
    // before iterating, so one entry cannot silently shadow another.
    ensure!(!zip.has_duplicate_names(), PATH);
    Ok(zip)
}

fn directory(name: &str, system: System, attrs: u32) -> Result<bool> {
    let kind = match system {
        System::Unix | System::OsDarwin => (attrs >> 16) & 0o170000,
        // The Go reader recognizes creator 11 as NTFS.
        System::Dos | System::MVS | System::VFAT if attrs & 0x10 != 0 => 0o040000,
        _ => 0,
    };
    let dir = name.ends_with('/') || kind == 0o040000;
    ensure!(
        kind != 0o120000 && (dir || !matches!(kind, 0o010000 | 0o020000 | 0o060000 | 0o140000)),
        PATH
    );
    Ok(dir)
}

fn read_error(e: std::io::Error) -> anyhow::Error {
    match e.to_string().as_str() {
        "Invalid checksum" => anyhow!("zip: checksum error"),
        _ if e.kind() == std::io::ErrorKind::UnexpectedEof => anyhow!("unexpected EOF"),
        _ => anyhow!(FORMAT),
    }
}
// Streaming ZIP writers put a second CRC after the compressed data. Go
// verifies this against the central directory, with or without a signature.
fn check_descriptor(code: &[u8], offset: Option<u64>, compressed: u64, crc: u32) -> Result<()> {
    let data = offset
        .and_then(|v| v.checked_add(compressed))
        .and_then(|n| usize::try_from(n).ok())
        .and_then(|n| code.get(n..))
        .ok_or_else(|| anyhow!("unexpected EOF"))?;
    let data = data.strip_prefix(b"PK\x07\x08").unwrap_or(data);
    ensure!(data.len() >= 12, "unexpected EOF");
    ensure!(data[..4] == crc.to_le_bytes(), "zip: checksum error");
    Ok(())
}

/// The checked content of a member, or its first bytes when it has more than
/// most of them.
fn content(
    code: &[u8],
    zip: &mut ZipArchive<Cursor<&[u8]>>,
    member: usize,
    most: usize,
) -> Result<Vec<u8>> {
    let file = zip.by_index(member).map_err(|_| anyhow!(FORMAT))?;
    let size = usize::try_from(file.size()).unwrap_or(usize::MAX);
    let descriptor = file.flags().is_using_data_descriptor();
    let crc = file.crc32();
    let start = file.data_start();
    let compressed = file.compressed_size();
    let mut bytes = Vec::with_capacity(size.min(most));
    // Read one extra byte to verify EOF/CRC, even on zero-length entries.
    let read = file.take(size.min(most) as u64 + 1).read_to_end(&mut bytes);
    // archive/zip permits an absent CRC only on non-streamed files.
    if let Err(e) = read
        && (descriptor || crc != 0 || e.to_string() != "Invalid checksum")
    {
        return Err(read_error(e));
    }
    ensure!(bytes.len() <= size, FORMAT);
    if bytes.len() > most {
        return Ok(bytes);
    }
    ensure!(bytes.len() == size, "unexpected EOF");
    if descriptor {
        check_descriptor(code, start, compressed, crc)?
    }
    Ok(bytes)
}

pub fn validate_code(code: &[u8], handler: &str) -> Result<Package> {
    ensure!(!code.is_empty() && code.len() <= MAX_CODE_BYTES, BAD_INPUT);
    let target = module(handler)?;
    let mut zip = archive(code)?;
    let mut seen = BTreeSet::new();
    let mut remaining = MAX_EXPANDED_BYTES;
    let mut entries = Vec::new();
    for i in 0..zip.len() {
        let info = zip.by_index_data(i).map_err(|_| anyhow!(INVALID))?;
        let raw = std::str::from_utf8(info.name_raw()).map_err(|_| anyhow!(PATH))?;
        let dir = directory(raw, info.system(), info.external_attributes())?;
        let name = raw.strip_suffix('/').unwrap_or(raw).to_owned();
        ensure!(
            !name.contains(['\\', '\0'])
                && name.split('/').all(|s| !matches!(s, "" | "." | ".."))
                && seen.insert(name.clone())
                && (dir || name.ends_with(".py") || package_metadata(&name)),
            PATH
        );
        ensure!(
            seen.len() <= MAX_ENTRIES && info.size() <= remaining as u64,
            LIMIT
        );
        let size = info.size() as usize;
        remaining -= size;
        let content = if dir {
            None
        } else {
            ensure!(
                matches!(
                    info.compression(),
                    CompressionMethod::Stored | CompressionMethod::Deflated
                ),
                "zip: unsupported compression algorithm"
            );
            Some(content(code, &mut zip, i, size)?)
        };
        entries.push(Entry { name, content });
    }
    ensure!(
        entries
            .iter()
            .any(|e| e.name == target && e.content.is_some()),
        "Handler module is missing from the ZIP"
    );
    Ok(Package { entries })
}

fn add(writer: &mut ZipWriter<Cursor<Vec<u8>>>, name: &str, source: &[u8]) -> Result<()> {
    let options = SimpleFileOptions::default().compression_method(CompressionMethod::Deflated);
    writer.start_file(name, options)?;
    writer.write_all(source)?;
    Ok(())
}

/// A file of an archive that has names of any kind.
pub struct Found<'a> {
    pub name: &'a [u8],
    pub regular: bool,
    member: usize,
}

/// An archive of the user, read file by file in the order of its directory.
pub struct Files<'a> {
    code: &'a [u8],
    zip: ZipArchive<Cursor<&'a [u8]>>,
}

impl<'a> Files<'a> {
    pub fn open(code: &'a [u8]) -> Result<Self> {
        let zip = ZipArchive::new(Cursor::new(code)).map_err(|_| anyhow!(INVALID))?;
        Ok(Self { code, zip })
    }

    /// All files but the directories. Two members may have one name.
    pub fn list(&self) -> Result<Vec<Found<'a>>> {
        // zip knows each name only once, so the names come from the directory.
        let mut at = usize::try_from(self.zip.central_directory_start())?;
        let mut all = Vec::new();
        while let Some(header) = self.code.get(at..at + 46)
            && header.starts_with(b"PK\x01\x02")
        {
            let size = |i: usize| usize::from(u16::from_le_bytes([header[i], header[i + 1]]));
            let end = at + 46 + size(28);
            let name = self
                .code
                .get(at + 46..end)
                .ok_or_else(|| anyhow!(INVALID))?;
            at = end + size(30) + size(32);
            let member = self
                .zip
                .index_for_name_raw(name)
                .ok_or_else(|| anyhow!(INVALID))?;
            let info = self
                .zip
                .by_index_data(member)
                .map_err(|_| anyhow!(INVALID))?;
            let text = String::from_utf8_lossy(name);
            let kind = directory(&text, info.system(), info.external_attributes());
            if !matches!(kind, Ok(true)) {
                all.push(Found {
                    name,
                    regular: kind.is_ok(),
                    member,
                });
            }
        }
        Ok(all)
    }

    /// Fails for a file that cannot be read, whatever its name is.
    pub fn check(&mut self, file: &Found<'_>) -> Result<()> {
        let member = self.zip.by_index(file.member);
        let how = member.map_err(|_| anyhow!(FORMAT))?.compression();
        ensure!(
            matches!(how, CompressionMethod::Stored | CompressionMethod::Deflated),
            "zip: unsupported compression algorithm"
        );
        Ok(())
    }

    /// The content of a file, or its first bytes when it has more than most.
    pub fn read(&mut self, file: &Found<'_>, most: usize) -> Result<Vec<u8>> {
        content(self.code, &mut self.zip, file.member, most)
    }
}

/// A new archive of files.
pub fn pack<'a>(files: impl IntoIterator<Item = (&'a str, &'a [u8])>) -> Result<Vec<u8>> {
    let mut writer = ZipWriter::new(Cursor::new(Vec::new()));
    for (name, data) in files {
        add(&mut writer, name, data)?;
    }
    Ok(writer.finish()?.into_inner())
}

/// Copy compressed members without recompressing guest code. The extra module
/// provides an entry point, but all code and results remain untrusted.
pub fn with_module(code: &[u8], file: &str, source: &[u8], handler: &str) -> Result<Vec<u8>> {
    let mut zip = archive(code)?;
    let mut writer = ZipWriter::new(Cursor::new(Vec::new()));
    // Never copy a claimed compressed range larger than the resulting
    // bundle can hold, even if multiple entries refer to overlapping data.
    let mut room = MAX_CODE_BYTES as u64;
    for i in 0..zip.len() {
        let member = zip.by_index_raw(i).map_err(|_| anyhow!(FORMAT))?;
        ensure!(member.name_raw() != file.as_bytes(), PATH);
        let name = std::str::from_utf8(member.name_raw()).map_err(|_| anyhow!(PATH))?;
        directory(name, member.system(), member.external_attributes())?;
        room = room
            .checked_sub(member.compressed_size())
            .ok_or_else(|| anyhow!(BAD_INPUT))?;
        writer.raw_copy_file(member)?;
    }
    add(&mut writer, file, source)?;
    let bytes = writer.finish()?.into_inner();
    validate_code(&bytes, handler)?;
    Ok(bytes)
}

#[derive(Debug, Default)]
pub struct Program {
    pub source: String,
    pub argv: Option<Vec<String>>,
}
#[derive(Debug)]
pub struct Bundle {
    pub code: Vec<u8>,
    pub handler: String,
    pub event: Vec<u8>,
}
fn event_bytes(value: &impl serde::Serialize) -> Result<Vec<u8>> {
    let event = serde_json::to_string(value)?
        .replace('&', r"\u0026")
        .replace('<', r"\u003c")
        .replace('>', r"\u003e")
        .replace('\u{2028}', r"\u2028")
        .replace('\u{2029}', r"\u2029");
    Ok(event.into_bytes())
}
impl Program {
    pub fn invocation(&self) -> Result<Bundle> {
        let event = event_bytes(&self.argv)?;
        let mut writer = ZipWriter::new(Cursor::new(Vec::new()));
        add(&mut writer, "run_program.py", RUN_PROGRAM)?;
        add(&mut writer, "script.py", self.source.as_bytes())?;
        Ok(Bundle {
            code: writer.finish()?.into_inner(),
            handler: "run_program.run".into(),
            event,
        })
    }
}
