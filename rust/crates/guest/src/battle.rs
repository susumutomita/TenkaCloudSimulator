//! Read-only Battle configuration admission. Parsing these operator inputs
//! does not load assets, establish a physical lease or start a server.
mod admission;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod capabilities;
mod document;
pub mod instance;
pub mod loader;
mod storage;
#[cfg(test)]
mod tests;

use crate::vm::prepare::Layout;
pub use admission::{DEFAULT_LIFETIME_MS, MAX_LIFETIME_MS, platform_supported, validate_platform};
use anyhow::Result;
pub use document::{strict_manifest, strict_runtime_document};
use std::path::Path;
pub use storage::bounded_regular;

pub const MAX_CONFIG_BYTES: usize = 65_536;

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Clock {
    pub domain: String,
    pub valid_from_ms: i64,
    pub valid_until_ms: i64,
}

#[derive(Debug, Clone)]
pub struct RuntimeFile {
    pub bundle_manifest: String,
    pub bundle_archive: String,
    pub manifest_sha256: String,
    pub session_image_sha256: String,
    pub runtime_directory: String,
    pub layout: Layout,
    pub image_ids: Vec<String>,
    pub lifetime_until_ms: i64,
    pub clock: Clock,
}

/// The caller supplies the wall-clock observation in Unix milliseconds.
/// Preserve Go's validation order. Neither the manifest nor archive is read.
pub fn read_runtime_file(path: &Path, now_ms: i64) -> Result<RuntimeFile> {
    let raw = bounded_regular(path, MAX_CONFIG_BYTES, true)?;
    let mut cfg = document::runtime(&raw)?;
    admission::paths_and_pins(&cfg)?;
    storage::private_directory(Path::new(&cfg.runtime_directory))?;
    admission::limits(&mut cfg, now_ms)?;
    Ok(cfg)
}
