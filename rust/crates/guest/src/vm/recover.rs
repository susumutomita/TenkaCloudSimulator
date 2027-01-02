//! Read-only inspection. A receipt alone cannot authorize replay of a start.
mod exit;
mod storage;
#[cfg(test)]
pub(super) mod tests;

use super::prepare::{Record, valid_private_endpoints};
use crate::{lease::Action, qga::Context};
use anyhow::{Context as _, Result, ensure};
pub use exit::check_exited;
use sha2::{Digest, Sha256};
use std::path::{Path, PathBuf};

/// This type intentionally has no launch, invocation or disk copy methods.
#[derive(Debug)]
pub struct Recovered {
    record: Record,
    directory: PathBuf,
}

impl Recovered {
    pub fn record(&self) -> &Record {
        &self.record
    }
    pub fn directory(&self) -> &Path {
        &self.directory
    }
    pub fn qmp_socket(&self) -> PathBuf {
        self.directory.join("qmp.sock")
    }
    pub fn qga_socket(&self) -> PathBuf {
        self.directory.join("qga.sock")
    }
}

/// The caller must supply the independently committed, immutable identity.
/// Neither successful inspection nor a missing file establishes lease state.
pub fn inspect_prepared(ctx: &Context, directory: &Path, expected: &Record) -> Result<Recovered> {
    ctx.check()?;
    ensure!(valid_receipt(expected), "invalid expected guest receipt");
    check_private_directory(directory)?;
    ensure!(
        valid_private_endpoints(directory, !expected.session_image_sha256.is_empty()),
        "invalid private guest control path"
    );
    let raw = storage::read_private(ctx, &directory.join("prepared.json"), 4096)?;
    let actual: Record = serde_json::from_slice(&raw).context("guest receipt identity mismatch")?;
    ensure!(actual == *expected, "guest receipt identity mismatch");
    // Every dynamic field of a valid receipt is restricted to ASCII that
    // serializes identically in encoding/json and serde_json.
    ensure!(
        raw == serde_json::to_vec(&actual)?,
        "noncanonical guest receipt"
    );
    let seed = storage::read_private(ctx, &directory.join("seed.iso"), 64 << 10)?;
    ensure!(
        format!("{:x}", Sha256::digest(seed)) == actual.seed_sha256,
        "guest seed integrity mismatch"
    );
    storage::check_disk(&directory.join("root.qcow2"))?;
    ctx.check()?;
    Ok(Recovered {
        record: actual,
        directory: directory.into(),
    })
}

pub(super) fn valid_hash(value: &str) -> bool {
    value.len() == 64 && value.bytes().all(lower_hex)
}

fn lower_hex(b: u8) -> bool {
    matches!(b, b'0'..=b'9' | b'a'..=b'f')
}

fn valid_uuid(uuid: &str) -> bool {
    crate::session::valid_uuid(uuid)
        && uuid.as_bytes()[14] == b'4'
        && matches!(uuid.as_bytes()[19], b'8' | b'9' | b'a' | b'b')
}

/// Validate the persisted identity without touching the host. This alone never proves exit.
pub(crate) fn valid_receipt(r: &Record) -> bool {
    (r.session_image_sha256.is_empty() || r.session_image_sha256 == r.base_sha256)
        && r.version == 1
        && valid_hash(&r.intent.fence)
        && r.intent.operation == 1
        && r.intent.action == Action::Acquire
        && r.intent.lease.is_empty()
        && r.lease.strip_prefix("vm-") == Some(r.intent.fence.as_str())
        && valid_uuid(&r.uuid)
        && valid_hash(&r.base_sha256)
        && valid_hash(&r.seed_sha256)
}

/// The owner must protect the directory and all ancestors from replacement.
pub(super) fn check_private_directory(path: &Path) -> Result<()> {
    let bytes = path.as_os_str().as_encoded_bytes();
    ensure!(
        path.is_absolute()
            && (bytes == b"/"
                || bytes[1..]
                    .split(|b| *b == b'/')
                    .all(|part| !matches!(part, b"" | b"." | b"..")))
            && !bytes.iter().any(|b| b",:\0\r\n".contains(b)),
        "invalid private guest directory spelling"
    );
    storage::check_directory(path)
}
