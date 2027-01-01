//! What a deployment holds: Python sources that are copied from objects in
//! Cloud Storage, so that a later change of an object changes no version.
use super::{
    admin::{Members, object, text},
    serve::bundle,
    store::Source,
};
use crate::PROJECT;
use crate::front::{Result, wrong};
use crate::rest::go_json;
use crate::text::lossy;
use serde_json::{Map, Value, json, value::RawValue};
use sha1::{Digest, Sha1};
use std::collections::BTreeMap;
use tenka_sim_python::package;
use tenka_sim_rules::gcp::appengine::source::{
    MOST_BYTES, MOST_FILES, object as locate, valid_path,
};

pub struct Deployed {
    /// A ZIP of the sources.
    pub code: Vec<u8>,
    pub files: i64,
    /// The deployment in JSON, as the API returns it.
    pub document: String,
}

type Files = BTreeMap<String, Vec<u8>>;

const TOO_MANY: &str = "A local App Engine deployment has at most 63 files.";
const TOO_LARGE: &str = "The deployment exceeds the local limit of 1 MiB of Python sources.";

/// Reads a deployment. fetch gives an object of at most so many bytes.
pub fn read(
    raw: &RawValue,
    mut fetch: impl FnMut(&str, &str, usize) -> Result<Source>,
) -> Result<Deployed> {
    let deployment: Members<'_> =
        object(raw.get()).ok_or_else(|| wrong("deployment must be a Deployment object."))?;
    for name in deployment.keys() {
        match name.as_str() {
            "zip" | "files" => {}
            "container" | "cloudBuildOptions" => {
                return Err(wrong(format!(
                    "deployment.{name} is not supported; deploy Python sources as a zip or files manifest."
                )));
            }
            _ => return Err(wrong(format!("Unknown field deployment.{name}."))),
        }
    }
    let mut fetch = |url: &str, most: usize| {
        let (bucket, name) = locate(url).map_err(wrong)?;
        // No object has a name that is not a text.
        let (bucket, name) = (String::from_utf8(bucket), String::from_utf8(name));
        let source = match (bucket, name) {
            (Ok(bucket), Ok(name)) => fetch(&bucket, &name, most)?,
            _ => Source::Missing,
        };
        match source {
            Source::Data(data) => Ok(data),
            Source::Missing => Err(wrong(format!(
                "Deployment source {url} is not an object in a Cloud Storage bucket of project {PROJECT}."
            ))),
            Source::TooLarge => Err(wrong(format!(
                "Deployment source {url} exceeds the local deployment size limit."
            ))),
        }
    };
    let (files, document) = match (deployment.get("zip"), deployment.get("files")) {
        (Some(_), Some(_)) => {
            return Err(wrong("deployment takes either zip or files, not both."));
        }
        (Some(zip), None) => from_zip(zip, &mut fetch)?,
        (None, Some(files)) => from_files(files, &mut fetch)?,
        (None, None) => return Err(wrong("deployment needs a zip or a files manifest.")),
    };
    if !files.contains_key("main.py") {
        return Err(wrong(
            "The deployment must contain main.py with a WSGI callable named app (the default entrypoint main:app).",
        ));
    }
    if files.values().map(Vec::len).sum::<usize>() > MOST_BYTES {
        return Err(wrong(TOO_LARGE));
    }
    let code = package::pack(&files).map_err(|e| e.to_string())?;
    if bundle(&code).is_none() {
        return Err(wrong(
            "The deployment exceeds the local runtime limits (64 files, 1 MiB expanded, 256 KiB compressed).",
        ));
    }
    Ok(Deployed {
        code,
        files: files.len() as i64,
        document: go_json(&document)?,
    })
}

type Fetch<'a> = &'a mut dyn FnMut(&str, usize) -> Result<Vec<u8>>;

fn from_zip(raw: &RawValue, fetch: Fetch<'_>) -> Result<(Files, Value)> {
    let info: Members<'_> =
        object(raw.get()).ok_or_else(|| wrong("deployment.zip must be a ZipInfo object."))?;
    let mut shown = json!({"sourceUrl":""});
    let mut most = None;
    for (name, value) in info {
        match name.as_str() {
            "sourceUrl" => {
                let url = text(value)
                    .ok_or_else(|| wrong("deployment.zip.sourceUrl must be a string."))?;
                shown["sourceUrl"] = url.into();
            }
            "filesCount" => {
                let count = value.get().parse::<i64>().ok();
                let count = count.and_then(|n| usize::try_from(n).ok()).ok_or_else(|| {
                    wrong("deployment.zip.filesCount must be a non-negative integer.")
                })?;
                most = Some(count);
                shown["filesCount"] = count.into();
            }
            _ => return Err(wrong(format!("Unknown field deployment.zip.{name}."))),
        }
    }
    let url = shown["sourceUrl"].as_str().unwrap_or_default();
    let files = unpack(&fetch(url, package::MAX_CODE_BYTES)?)?;
    if most.is_some_and(|most| most < files.len()) {
        return Err(wrong(
            "deployment.zip.filesCount must be at least the number of files in the zip.",
        ));
    }
    Ok((files, json!({"zip":shown})))
}

fn from_files(raw: &RawValue, fetch: Fetch<'_>) -> Result<(Files, Value)> {
    let manifest: BTreeMap<String, Option<Members<'_>>> = object(raw.get())
        .filter(|files| !files.is_empty())
        .ok_or_else(|| wrong("deployment.files must map file paths to FileInfo objects."))?;
    if manifest.len() > MOST_FILES {
        return Err(wrong(TOO_MANY));
    }
    let (mut files, mut shown, mut room) = (Files::new(), Map::new(), MOST_BYTES);
    for (path, info) in manifest {
        if !valid_path(&path) {
            return Err(wrong(format!(
                "deployment.files may contain only Python sources (.py) with safe relative paths: {path}"
            )));
        }
        let mut entry = BTreeMap::new();
        for (name, value) in info.unwrap_or_default() {
            let value = text(value)
                .filter(|_| matches!(name.as_str(), "sourceUrl" | "sha1Sum" | "mimeType"))
                .ok_or_else(|| {
                    wrong(format!(
                        "deployment.files.{path} has an unknown or non-string field {name}."
                    ))
                })?;
            entry.insert(name, value);
        }
        entry.retain(|name, value| name == "sourceUrl" || !value.is_empty());
        let url = entry.entry("sourceUrl".into()).or_default();
        let data = fetch(url, room)?;
        if let Some(sum) = entry.get("sha1Sum") {
            let actual = Sha1::digest(&data);
            let actual: String = actual.iter().map(|b| format!("{b:02x}")).collect();
            if !sum.eq_ignore_ascii_case(&actual) {
                return Err(wrong(format!(
                    "deployment.files.{path}.sha1Sum does not match the Cloud Storage object."
                )));
            }
        }
        room -= data.len();
        shown.insert(path.clone(), json!(entry));
        files.insert(path, data);
    }
    Ok((files, json!({"files":shown})))
}

/// The sources in a ZIP. Its directories have no meaning.
fn unpack(data: &[u8]) -> Result<Files> {
    let broken = |_| wrong("The deployment zip could not be read.");
    let unsafe_path = |name: &str| {
        wrong(format!(
            "The deployment zip may contain only Python sources (.py) with safe unique relative paths: {name}"
        ))
    };
    let mut zip = package::open(data).map_err(broken)?;
    if let Some(name) = package::repeated(data, &zip) {
        return Err(unsafe_path(&lossy(name)));
    }
    let (mut files, mut room) = (Files::new(), MOST_BYTES);
    for i in 0..zip.len() {
        let entry = zip.by_index_data(i).map_err(|e| broken(e.into()))?;
        let name = lossy(entry.name_raw());
        match package::directory(&name, entry.system(), entry.external_attributes()) {
            Ok(true) => continue,
            Ok(false) if valid_path(&name) && entry.name_raw() == name.as_bytes() => {}
            _ => return Err(unsafe_path(&name)),
        }
        if files.len() >= MOST_FILES {
            return Err(wrong(TOO_MANY));
        }
        let content = package::content(data, &mut zip, i, room).map_err(broken)?;
        room = room
            .checked_sub(content.len())
            .ok_or_else(|| wrong(TOO_LARGE))?;
        files.insert(name, content);
    }
    Ok(files)
}
