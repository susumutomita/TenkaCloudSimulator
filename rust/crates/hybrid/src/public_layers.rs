//! The content of public Lambda layers. AWS shows it only to a signed request, and
//! the simulator sends none. The publishers of the layers in the catalog build them
//! from public packages, so the simulator does the same with the same files.
#![expect(
    clippy::disallowed_methods,
    reason = "the private directory of a native simulator"
)]
mod download;
#[cfg(test)]
mod tests;

use crate::{
    clock::Ctx,
    ports::PublicLayers,
    provision::zip::{Archive, Writer},
    sign::hex,
    support::replace_file,
};
use anyhow::{Context, Result, anyhow, bail, ensure};
use regex::Regex;
use serde::Deserialize;
use sha2::{Digest, Sha256};
use std::{
    collections::BTreeMap,
    fs,
    path::PathBuf,
    sync::{LazyLock, Mutex, PoisonError},
};
use tokio::runtime::Handle;

/// tools/aws-public-layers/catalog.py writes the catalog.
const CATALOG: &str = include_str!("../../../../internal/aws/publiclayer/layers.json");
/// Bytes of one package file.
const PACKAGE_LIMIT: usize = 32 << 20;
/// Lambda's limit for the files of a layer.
const CONTENT_LIMIT: u64 = 250 << 20;

#[derive(Clone, Deserialize)]
struct Layer {
    name: String,
    files: Vec<String>,
}

#[derive(Clone, Deserialize)]
struct Source {
    url: String,
    sha256: String,
}

#[derive(Clone, Deserialize)]
struct Catalog {
    layers: Vec<Layer>,
    files: BTreeMap<String, Source>,
}

static PUBLISHED: LazyLock<Catalog> =
    LazyLock::new(|| serde_json::from_str(CATALOG).expect("the catalog of this program"));
static VERSION: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^arn:aws:lambda:[a-z0-9-]+:([0-9]{12}:layer:[A-Za-z0-9_-]+):([0-9]+)$")
        .expect("the pattern is valid")
});

/// Reads what an address has, up to a number of bytes.
type Download = Box<dyn Fn(&Ctx, &str, usize) -> Result<Vec<u8>> + Send + Sync>;

/// Keeps the packages that it has downloaded in one directory, which only the owner
/// can read or change.
pub struct Layers {
    directory: PathBuf,
    catalog: Catalog,
    download: Download,
    /// One download of a package is enough.
    turn: Mutex<()>,
}

impl Layers {
    /// The proxies of the environment apply to downloads, which use the connections of
    /// `runtime`.
    pub fn new(directory: PathBuf, runtime: Handle) -> Self {
        let download =
            move |ctx: &Ctx, url: &str, limit| runtime.block_on(download::get(ctx, url, limit));
        Self {
            directory,
            catalog: PUBLISHED.clone(),
            download: Box::new(download),
            turn: Mutex::default(),
        }
    }

    /// The same version always has the same bytes, so a caller can compare them with an
    /// earlier copy.
    fn build(&self, ctx: &Ctx, arn: &str, files: &[String]) -> Result<Vec<u8>> {
        let (mut contents, mut packages) = (BTreeMap::new(), Vec::new());
        let mut size = 0u64;
        for name in files {
            let data = self.fetch(ctx, name)?;
            for file in open(&data, name)?.files {
                let packaged = String::from_utf8_lossy(&file.name).into_owned();
                let Some(target) = installed(&packaged) else {
                    continue;
                };
                size = size.saturating_add(file.uncompressed);
                if !valid_path(&target) || contents.contains_key(&target) {
                    bail!("the package {name} has the unexpected file {packaged:?}");
                }
                ensure!(
                    size <= CONTENT_LIMIT,
                    "the packages of {arn} exceed 250 MiB"
                );
                contents.insert(target, (packages.len(), file));
            }
            packages.push((name, data));
        }
        let archives = packages
            .iter()
            .map(|(name, data)| open(data, name))
            .collect::<Result<Vec<_>>>()?;
        // The files have one order and no times.
        let mut writer = Writer::default();
        for (name, (package, file)) in contents {
            // The reader checks the size and the checksum of the entry.
            let content = archives[package].open(&file);
            let permissions = if name.ends_with(".so") { 0o755 } else { 0o644 };
            content
                .and_then(|content| writer.create_as(name.as_bytes(), permissions, &content))
                .map_err(|error| anyhow!("the packaged file {name:?} is damaged: {error}"))?;
        }
        Ok(writer.finish())
    }

    /// A package, from the directory if an earlier call stored it. The digest in the
    /// catalog decides in both cases.
    fn fetch(&self, ctx: &Ctx, name: &str) -> Result<Vec<u8>> {
        let _turn = self.turn.lock().unwrap_or_else(PoisonError::into_inner);
        let from = self.catalog.files.get(name);
        let from = from.with_context(|| format!("the catalog lacks the package {name}"))?;
        let intact = |data: &[u8]| hex(&Sha256::digest(data)) == from.sha256;
        let stored = self.directory.join(format!("{}.whl", from.sha256));
        let usable = fs::symlink_metadata(&stored)
            .is_ok_and(|about| about.is_file() && about.len() <= PACKAGE_LIMIT as u64);
        if usable
            && let Ok(data) = fs::read(&stored)
            && intact(&data)
        {
            return Ok(data);
        }
        let data = (self.download)(ctx, &from.url, PACKAGE_LIMIT + 1)
            .map_err(|error| anyhow!("cannot download the package {name}: {error:#}"))?;
        ensure!(
            intact(&data),
            "cannot download the package {name}: its SHA-256 differs from the one in the catalog"
        );
        // A file under its final name is complete. Whoever replaces it writes the same
        // bytes.
        replace_file(&stored, &data).with_context(|| format!("cannot keep the package {name}"))?;
        Ok(data)
    }
}

impl PublicLayers for Layers {
    fn archive(&self, ctx: &Ctx, arn: &str) -> Result<Option<Vec<u8>>> {
        let Some(named) = VERSION.captures(arn) else {
            return Ok(None);
        };
        let name = format!("{}:{}", &named[1], &named[2]);
        match self.catalog.layers.iter().find(|layer| layer.name == name) {
            Some(layer) => self.build(ctx, arn, &layer.files).map(Some),
            None => Ok(None),
        }
    }

    fn similar(&self, arn: &str) -> Vec<String> {
        let Some(named) = VERSION.captures(arn) else {
            return Vec::new();
        };
        let layer = format!("{}:", &named[1]);
        let layers = self.catalog.layers.iter();
        layers
            .filter_map(|one| one.name.strip_prefix(&layer).map(str::to_owned))
            .collect()
    }
}

fn open<'a>(data: &'a [u8], name: &str) -> Result<Archive<'a>> {
    Archive::new(data).map_err(|_| anyhow!("the package {name} is not a zip file"))
}

/// Where pip puts a file of a wheel, below the directory of the layer. Nothing for a
/// file that the publisher leaves out.
fn installed(name: &str) -> Option<String> {
    let (first, rest) = name.split_once('/').unwrap_or((name, ""));
    let name = if first.ends_with(".data") {
        match rest.split_once('/').unwrap_or((rest, "")) {
            ("purelib" | "platlib", file) => file,
            _ => return None, // scripts, headers and data files
        }
    } else {
        name
    };
    let folder = name.rsplit_once('/').map_or("", |(folder, _)| folder);
    let left_out = name.is_empty()
        || name.ends_with('/')
        || name.ends_with(".pyc")
        || folder.split('/').any(|part| part == "tests");
    (!left_out).then(|| format!("python/{name}"))
}

/// Whether a path stays below its directory and has one spelling.
fn valid_path(path: &str) -> bool {
    !path.contains('\u{fffd}') && path.split('/').all(|part| !matches!(part, "" | "." | ".."))
}
