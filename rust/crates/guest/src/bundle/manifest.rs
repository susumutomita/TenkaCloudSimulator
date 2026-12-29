//! Pure checks on the typed, pinned manifest. Host names use Go's spellings.
use super::*;
use serde::{Deserialize, Serialize};
use std::env::consts;

#[derive(Default, Clone, Debug, Eq, PartialEq, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
pub struct File {
    pub path: String,
    pub size: i64,
    pub sha256: String,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub executable: bool,
}

#[derive(Default, Clone, Debug, Eq, PartialEq, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields, rename_all = "camelCase")]
pub struct Manifest {
    pub os: String,
    pub arch: String,
    pub archive_sha256: String,
    pub files: Vec<File>,
}

fn digest(value: &str) -> bool {
    value.len() == 64 && value.bytes().all(|c| matches!(c, b'0'..=b'9'|b'a'..=b'f'))
}

fn relative(name: &str) -> bool {
    !name.contains(['\\', ':', '\0']) && name.split('/').all(|s| !matches!(s, "" | "." | ".."))
}

pub(super) const OS: &str = if cfg!(target_os = "macos") {
    "darwin"
} else {
    consts::OS
};
pub(super) const ARCH: &str = if cfg!(target_arch = "aarch64") {
    "arm64"
} else if cfg!(target_arch = "x86_64") {
    "amd64"
} else if cfg!(target_arch = "x86") {
    "386"
} else {
    consts::ARCH
};

impl Manifest {
    pub(super) fn validate(&self) -> Result<BTreeMap<String, File>> {
        ensure!(
            self.os == OS && self.arch == ARCH,
            "guest bundle host platform mismatch"
        );
        ensure!(
            digest(&self.archive_sha256) && (1..=MAX_FILES).contains(&self.files.len()),
            "invalid guest bundle manifest"
        );
        let mut left = MAX_BYTES;
        let mut files = BTreeMap::new();
        for file in &self.files {
            ensure!(
                relative(&file.path) && (0..=left).contains(&file.size) && digest(&file.sha256),
                "invalid guest bundle file"
            );
            ensure!(
                files.insert(file.path.clone(), file.clone()).is_none(),
                "duplicate guest bundle file"
            );
            left -= file.size;
        }
        for path in files.keys() {
            let prefix = format!("{path}/");
            let mut successors = files.range(prefix.clone()..);
            ensure!(
                successors
                    .next()
                    .is_none_or(|(name, _)| !name.starts_with(&prefix)),
                "guest bundle file/directory conflict"
            );
        }
        Ok(files)
    }
}
