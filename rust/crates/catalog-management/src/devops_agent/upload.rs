//! What a request does to the files of an asset. An upload is checked and kept,
//! never run or written to a path of the host.
use super::{
    frontmatter, invalid,
    types::{ASSET_BYTES, METADATA_BYTES, SKILL_FILES},
};
use crate::archive::unzip::{Entry, unzip};
use sha2::{Digest, Sha256};
use tenka_sim_aws_catalog::{
    attach::{Input, fault},
    dispatch::Fields,
    handover::quote,
    raw::{Raw, encode},
    value::{Canonical, Failure},
};

/// "up to 1.5 MB of UTF-8 text".
const TEXT_BYTES: usize = 3 << 19;
/// Bounds of the simulator. Folders have entries too.
const ENTRIES: usize = 2 * SKILL_FILES;
pub(super) const FILE_METADATA: usize = 4 << 10;
const PATH: usize = 512;

/// A file of an asset.
#[derive(Clone, Default)]
pub(super) struct File {
    pub id: i64,
    pub path: String,
    /// Nothing where a request keeps the content.
    pub body: Option<Vec<u8>>,
    pub text: bool,
    pub size: i64,
    pub digest: String,
    pub metadata: Option<Fields>,
    pub created: String,
    pub updated: String,
}

impl File {
    fn hold(&mut self, body: Vec<u8>, text: bool) {
        self.size = body.len() as i64;
        self.text = text;
        self.digest = Sha256::digest(&body)
            .iter()
            .map(|byte| format!("{byte:02x}"))
            .collect();
        self.body = Some(body);
    }
}

#[derive(Default)]
pub(super) struct Change {
    pub metadata: Option<Fields>,
    pub files: Vec<File>,
    /// Whether the files replace every file of the asset.
    pub all: bool,
    /// The name and the description that the files of an archive give a skill.
    pub front: Option<Result<(String, String), Failure>>,
    /// The path of a file to remove.
    pub drop: Option<String>,
    /// Whether the path of a file must be new, or known.
    pub new: Option<bool>,
}

pub(super) fn too_large(message: String) -> Failure {
    fault("limit", "ContentSizeExceededException", message)
}

/// Metadata can be any JSON value in the model.
fn metadata(holder: &Input, limit: usize) -> Result<Option<Fields>, Failure> {
    let value = match holder.get("metadata") {
        None | Some(Canonical::Document(Raw::Null)) => return Ok(None),
        Some(value) => value.stored()?,
    };
    if !matches!(value, Raw::Object(_)) {
        return Err(invalid("metadata must be a JSON object."));
    }
    match (encode(&value), value) {
        (Ok(text), Raw::Object(fields)) if text.len() <= limit => Ok(Some(fields)),
        _ => Err(invalid(format!(
            "metadata must be at most {limit} bytes of JSON."
        ))),
    }
}

/// Take only a path that stays inside of its asset.
fn inside(path: &[u8]) -> Result<(), Failure> {
    if path.len() > PATH {
        return Err(invalid(format!(
            "A path must have at most {PATH} characters."
        )));
    }
    if path
        .split(|b| *b == b'/')
        .any(|part| matches!(part, b"" | b"." | b".."))
    {
        return Err(invalid(format!(
            "The path {} must name a file inside of the asset, without empty segments, . or ..",
            shown(path)
        )));
    }
    Ok(())
}

/// A quoted name, which an archive can give in any encoding.
fn shown(name: &[u8]) -> String {
    let mut out = String::from("\"");
    for chunk in name.utf8_chunks() {
        let valid = quote(chunk.valid());
        out.push_str(&valid[1..valid.len() - 1]);
        out.extend(chunk.invalid().iter().map(|byte| format!("\\x{byte:02x}")));
    }
    out + "\""
}

fn object<'a>(holder: &'a Input, member: &str) -> Option<&'a Input> {
    match holder.get(member)? {
        Canonical::Object(fields) => Some(fields),
        _ => None,
    }
}

fn string(holder: &Input, member: &str) -> String {
    match holder.get(member) {
        Some(Canonical::String(text)) => text.clone(),
        _ => String::new(),
    }
}

fn blob(holder: &Input, member: &str) -> Vec<u8> {
    match holder.get(member) {
        Some(Canonical::Blob(data)) => data.clone(),
        _ => Vec::new(),
    }
}

/// Read the union of text and bytes.
fn body(file: &mut File, body: Option<&Input>) -> Result<(), Failure> {
    let Some(body) = body else {
        file.hold(Vec::new(), false);
        return Ok(());
    };
    match body.get("text") {
        Some(Canonical::String(text)) if text.len() > TEXT_BYTES => Err(too_large(format!(
            "A text must be at most {TEXT_BYTES} bytes."
        ))),
        Some(Canonical::String(text)) => {
            file.hold(text.clone().into(), true);
            Ok(())
        }
        _ => {
            file.hold(blob(body, "bytes"), false);
            Ok(())
        }
    }
}

/// The change of CreateAsset and UpdateAsset.
pub(super) fn asset(input: &Input) -> Result<Change, Failure> {
    let mut change = Change {
        metadata: metadata(input, METADATA_BYTES)?,
        ..Change::default()
    };
    let Some(content) = object(input, "content") else {
        return Ok(change);
    };
    if content.contains_key("sourceUrl") {
        return Err(invalid(
            "content.sourceUrl is not supported: the simulator fetches nothing from a repository.",
        ));
    }
    if let Some(archive) = object(content, "zip") {
        change.files = unpack(&blob(archive, "zipFile"))?;
        change.all = true;
        change.front = Some(skill(&change.files));
    } else if let Some(single) = object(content, "file") {
        let mut file = File {
            path: string(single, "path"),
            ..File::default()
        };
        inside(file.path.as_bytes())?;
        file.metadata = metadata(single, FILE_METADATA)?;
        body(&mut file, object(single, "body"))?;
        change.files.push(file);
    }
    Ok(change)
}

fn file(input: &Input) -> Result<File, Failure> {
    let mut file = File {
        path: string(input, "path"),
        ..File::default()
    };
    inside(file.path.as_bytes())?;
    file.metadata = metadata(input, FILE_METADATA)?;
    if let Some(content) = object(input, "content") {
        body(&mut file, Some(content))?;
    }
    Ok(file)
}

pub(super) fn create(input: &Input) -> Result<Change, Failure> {
    Ok(Change {
        files: vec![file(input)?],
        new: Some(true),
        ..Change::default()
    })
}

pub(super) fn update(input: &Input) -> Result<Change, Failure> {
    Ok(Change {
        files: vec![file(input)?],
        new: Some(false),
        ..Change::default()
    })
}

pub(super) fn delete(input: &Input) -> Result<Change, Failure> {
    Ok(Change {
        drop: Some(string(input, "path")),
        ..Change::default()
    })
}

fn full() -> Failure {
    too_large(format!(
        "The files of an archive must be at most {ASSET_BYTES} bytes together."
    ))
}

/// Check the number of entries, their names and the sizes that they state, and
/// count the files.
fn admit(entries: &[Entry]) -> Result<(), Failure> {
    let letter = |b: &u8| b.is_ascii_alphanumeric() || b"_./ ()-".contains(b);
    if entries.len() > ENTRIES {
        return Err(invalid(format!(
            "A zip archive must have at most {ENTRIES} entries."
        )));
    }
    let (mut seen, mut left, mut files) = (Vec::new(), ASSET_BYTES as u64, 0);
    for entry in entries {
        let folder = entry.name.ends_with(b"/");
        let name = entry.name.strip_suffix(b"/").unwrap_or(&entry.name);
        inside(name)?;
        let shown = || shown(name);
        if !name.iter().all(letter) {
            return Err(invalid(format!(
                "The path {} has a character that no path of an asset has.",
                shown()
            )));
        }
        if seen.contains(&name) {
            return Err(invalid(format!(
                "The archive has the path {} twice.",
                shown()
            )));
        }
        if entry.encrypted {
            return Err(invalid(format!("The entry {} is encrypted.", shown())));
        }
        if !folder && !entry.regular {
            return Err(invalid(format!(
                "The entry {} is not a regular file.",
                shown()
            )));
        }
        left = left.checked_sub(entry.size).ok_or_else(full)?;
        seen.push(name);
        files += usize::from(!folder);
    }
    if files > SKILL_FILES {
        return Err(invalid(format!(
            "A zip archive must have at most {SKILL_FILES} files."
        )));
    }
    Ok(())
}

/// The files of an archive. Nothing is expanded before every entry is checked.
fn unpack(data: &[u8]) -> Result<Vec<File>, Failure> {
    if data.len() > ASSET_BYTES {
        return Err(too_large(format!(
            "A zip archive must be at most {ASSET_BYTES} bytes."
        )));
    }
    let entries =
        unzip(data).ok_or_else(|| invalid("content.zip.zipFile is not a zip archive."))?;
    admit(&entries)?;
    let mut files = Vec::new();
    for entry in entries.iter().filter(|entry| !entry.name.ends_with(b"/")) {
        let body = entry
            .content(data)
            .ok_or_else(|| invalid(format!("The entry {} cannot be read.", shown(&entry.name))))?;
        let text = !body.contains(&0) && std::str::from_utf8(&body).is_ok();
        let mut file = File {
            path: String::from_utf8_lossy(&entry.name).into(),
            ..File::default()
        };
        file.hold(body, text);
        files.push(file);
    }
    Ok(files)
}

/// The name and the description that the files of a skill give it.
fn skill(files: &[File]) -> Result<(String, String), Failure> {
    let start = files
        .iter()
        .find(|file| file.path == "SKILL.md" && file.text)
        .and_then(|file| file.body.as_deref())
        .ok_or_else(|| invalid("The archive of a skill needs a SKILL.md file at its root."))?;
    frontmatter::read(start).ok_or_else(|| {
        invalid(format!(
            "SKILL.md must start with frontmatter of at most {} bytes that has a name and a description.",
            frontmatter::BYTES
        ))
    })
}
