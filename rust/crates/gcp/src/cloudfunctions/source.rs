//! The source of a function: an archive in Cloud Storage of which the function
//! keeps a copy, so that a later change of the object does not change it.
use crate::{front::Result, front::wrong, jobs, message::quoted};
use flate2::read::MultiGzDecoder;
use rusqlite::{OptionalExtension, Transaction};
use std::{collections::BTreeMap, io::Read};
use tenka_sim_python::package::{
    self, Files, MAX_CODE_BYTES, MAX_EXPANDED_BYTES, package_metadata,
};
use tenka_sim_rules::gcp::{
    ENVIRONMENT,
    cloudfunctions::{File, StorageSource, check_requirements},
};

const GUEST: &[u8] = include_bytes!("../../../../../internal/gcp/cloudfunctions/guest.py");
/// The module of the simulator in the bundle of a function.
const GUEST_FILE: &str = "_tcsim_functions.py";
pub const HANDLER: &str = "_tcsim_functions.handle";
/// The bytes of all files. It leaves room for the module of the simulator.
const MOST_EXPANDED: usize = MAX_EXPANDED_BYTES - (32 << 10);

/// The bundle of a source that the interpreter runs, and the object with the
/// generation that was read.
pub fn fetch(call: &jobs::Call<'_>, from: &StorageSource) -> Result<(Vec<u8>, StorageSource)> {
    if from.bucket.is_empty() || from.object.is_empty() {
        return Err(wrong(
            "buildConfig.source.storageSource needs a bucket and an object.",
        ));
    }
    let (data, generation) = jobs::transact(call.db, |tx| read(tx, from))?;
    let generation = generation.to_string();
    if !from.generation.is_empty() && from.generation != generation {
        return Err(wrong(format!(
            "The source object has the generation {generation}. The simulator keeps no older ones."
        )));
    }
    let files = unpack(&data)?;
    if !files.contains_key("main.py") {
        return Err(wrong("The source has no main.py at its root."));
    }
    if let Some(file) = files.get("requirements.txt") {
        check_requirements(&String::from_utf8_lossy(file), |line| quoted(line, 200))?;
    }
    let resolved = StorageSource {
        generation,
        ..from.clone()
    };
    Ok((bundle(&files)?, resolved))
}

fn read(tx: &Transaction<'_>, from: &StorageSource) -> Result<(Vec<u8>, i64)> {
    let owned = "FROM gcp_storage_buckets b JOIN gcp_storage_objects o
         ON o.environment=b.environment AND o.bucket=b.name
         WHERE b.environment=? AND b.name=? AND o.name=? AND b.project=?";
    let at = [
        ENVIRONMENT,
        &from.bucket,
        &from.object,
        crate::PROJECT.get(),
    ];
    let size: Option<i64> = tx
        .query_row(&format!("SELECT length(o.data) {owned}"), at, |r| r.get(0))
        .optional()?;
    let first = |text: &str, most: usize| text.chars().take(most).collect::<String>();
    let size = size.ok_or_else(|| {
        wrong(format!(
            "The source gs://{}/{} is not an object in a bucket of the project.",
            first(&from.bucket, 100),
            first(&from.object, 1024)
        ))
    })?;
    if size > MAX_CODE_BYTES as i64 {
        return Err(wrong(format!(
            "The source is larger than the limit of the simulator, {MAX_CODE_BYTES} bytes."
        )));
    }
    Ok(
        tx.query_row(&format!("SELECT o.data, o.generation {owned}"), at, |r| {
            Ok((r.get(0)?, r.get(1)?))
        })?,
    )
}

/// The files that were read so far.
struct Unpacked {
    files: BTreeMap<String, Vec<u8>>,
    left: usize,
}

/// A name as a refusal writes it, also one that is not UTF-8.
fn shown(name: &[u8]) -> String {
    let (mut out, mut left) = (String::from("\""), 200);
    for chunk in name.utf8_chunks() {
        let text = quoted(chunk.valid(), left);
        out.push_str(&text[1..text.len() - 1]);
        left = left.saturating_sub(chunk.valid().chars().count());
        for byte in chunk.invalid().iter().take(left) {
            out.push_str(&format!("\\x{byte:02x}"));
        }
        left = left.saturating_sub(chunk.invalid().len());
    }
    out.push('"');
    out
}

impl Unpacked {
    /// read gives at most so many bytes of the file and one more, None when it
    /// is damaged.
    fn add(
        &mut self,
        name: &[u8],
        regular: bool,
        read: impl FnOnce(usize) -> Option<Vec<u8>>,
    ) -> Result<()> {
        let name = name.strip_prefix(b"./").unwrap_or(name);
        let text = std::str::from_utf8(name).ok();
        File {
            name: text,
            shown: &shown(name),
            regular,
            taken: text.is_some_and(|name| self.files.contains_key(name)),
            metadata: text.is_some_and(package_metadata),
            before: self.files.len(),
        }
        .check(|name| quoted(name, 200))?;
        let data = read(self.left).ok_or_else(unreadable)?;
        self.left = self.left.checked_sub(data.len()).ok_or_else(|| {
            wrong(format!(
                "The files of the source are larger than the limit of the simulator, {MOST_EXPANDED} bytes."
            ))
        })?;
        self.files.insert(text.unwrap_or_default().into(), data);
        Ok(())
    }
}

fn unreadable() -> crate::front::Fault {
    wrong("The source is not a readable .zip or .tar.gz file.")
}

/// The files of a .zip or a .tar.gz.
fn unpack(data: &[u8]) -> Result<BTreeMap<String, Vec<u8>>> {
    let mut out = Unpacked {
        files: BTreeMap::new(),
        left: MOST_EXPANDED,
    };
    if data.starts_with(&[0x1f, 0x8b]) {
        untar(data, &mut out)?;
        return Ok(out.files);
    }
    let mut zip = Files::open(data).map_err(|_| unreadable())?;
    for file in zip.list().map_err(|_| unreadable())? {
        zip.check(&file).map_err(|_| unreadable())?;
        out.add(file.name, file.regular, |most| zip.read(&file, most).ok())?;
    }
    Ok(out.files)
}

fn untar(data: &[u8], out: &mut Unpacked) -> Result<()> {
    // The headers and the padding of a tar file take room besides its content.
    let expanded = MultiGzDecoder::new(data).take(2 * MAX_EXPANDED_BYTES as u64);
    let mut tar = tar::Archive::new(expanded);
    for entry in tar.entries().map_err(|_| unreadable())? {
        let mut entry = entry.map_err(|_| unreadable())?;
        let name = entry.path_bytes().into_owned();
        // Before POSIX a directory was a file with a slash at its end.
        let old = entry.header().as_bytes()[156] == 0;
        let kind = entry.header().entry_type();
        if kind.is_dir() || kind.is_pax_global_extensions() || old && name.ends_with(b"/") {
            continue;
        }
        out.add(&name, kind.is_file(), |most| {
            let mut data = Vec::new();
            let limit = most as u64 + 1;
            entry.by_ref().take(limit).read_to_end(&mut data).ok()?;
            Some(data)
        })?;
    }
    Ok(())
}

fn bundle(files: &BTreeMap<String, Vec<u8>>) -> Result<Vec<u8>> {
    let files = files
        .iter()
        .map(|(name, data)| (name.as_str(), data.as_slice()));
    let packed = package::pack(files).map_err(|error| error.to_string())?;
    package::with_module(&packed, GUEST_FILE, GUEST, HANDLER).map_err(|error| {
        wrong(format!(
            "The source does not fit into the interpreter of the simulator: {error}."
        ))
    })
}
