//! Private deployment preparation. A receipt is neither proof of execution
//! nor proof that a machine has stopped. The trusted owner persists the
//! acquire intent first and binds this exact result before any handoff.
mod storage;
pub(super) use storage::with_file;
#[cfg(test)]
mod tests;

use super::recover::{check_private_directory, valid_hash};
use crate::{
    bundle::Bundle,
    lease::{Action, Intent},
    qga::Context,
    seed::{self, Ipv4Network},
};
use anyhow::{Result, ensure};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::{
    io,
    path::{Path, PathBuf},
};

pub const MAX_DISK_BYTES: i64 = 4 << 30;
pub const MAX_VIRTUAL_DISK_BYTES: u64 = 32 << 30;
const MAX_SOCKET_PATH: usize = if cfg!(target_os = "macos") { 103 } else { 107 };
const DEFAULT_MEMORY_MIB: i64 = 1024;

#[derive(Clone, Debug)]
pub struct Layout {
    pub emulator: String,
    pub firmware: String,
    pub base_disk: String,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Record {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub session_image_sha256: String,
    pub version: i64,
    pub intent: Intent,
    pub lease: String,
    pub uuid: String,
    pub base_sha256: String,
    pub seed_sha256: String,
}

/// Private files outlive this value. Only a lifecycle owner with independent
/// evidence of exit may discard them. Never remove a deployment on Drop.
#[derive(Debug)]
pub struct Prepared {
    network: Option<Ipv4Network>,
    record: Record,
    directory: PathBuf,
    pub(super) emulator: PathBuf,
    pub(super) firmware: PathBuf,
    pub(super) memory_mib: i64,
}
impl Prepared {
    pub fn record(&self) -> &Record {
        &self.record
    }
    pub fn directory(&self) -> &Path {
        &self.directory
    }
    pub fn network(&self) -> Option<&Ipv4Network> {
        self.network.as_ref()
    }
    pub fn qmp_socket(&self) -> PathBuf {
        self.directory.join("qmp.sock")
    }
    pub fn qga_socket(&self) -> PathBuf {
        self.directory.join("qga.sock")
    }
    pub fn session_socket(&self) -> Option<PathBuf> {
        (!self.record.session_image_sha256.is_empty()).then(|| self.directory.join("session.sock"))
    }
    pub fn set_memory(&mut self, mib: i64) -> Result<()> {
        ensure!(
            (DEFAULT_MEMORY_MIB..=4 * DEFAULT_MEMORY_MIB).contains(&mib),
            "guest memory must be 1024 to 4096 MiB"
        );
        self.memory_mib = mib;
        Ok(())
    }
    pub fn discard(&self) -> Result<()> {
        storage::remove(&self.directory)
    }
}
pub(super) fn valid_private_endpoints(dir: &Path, session: bool) -> bool {
    ["qmp.sock", "qga.sock", "session.sock"]
        .into_iter()
        .take(if session { 3 } else { 2 })
        .all(|name| dir.join(name).as_os_str().len() <= MAX_SOCKET_PATH)
}
pub fn validate_session_image(bundle: &Bundle, layout: &Layout, expected: &str) -> Result<()> {
    ensure!(valid_hash(expected), "pinned session image required");
    ensure!(
        bundle.info(&layout.base_disk)?.sha256 == expected,
        "session image pin mismatch"
    );
    Ok(())
}

pub fn prepare(
    ctx: &Context,
    parent: &Path,
    bundle: &Bundle,
    layout: &Layout,
    intent: Intent,
    user_data: &[u8],
    entropy: impl FnOnce(&mut [u8; 16]) -> io::Result<()>,
) -> Result<Prepared> {
    materialize(
        ctx, parent, bundle, layout, intent, user_data, None, None, entropy,
    )
}
#[allow(
    clippy::too_many_arguments,
    reason = "same explicit preparation inputs as guestvm plus injected entropy"
)]
pub(super) fn materialize(
    ctx: &Context,
    parent: &Path,
    bundle: &Bundle,
    layout: &Layout,
    intent: Intent,
    user_data: &[u8],
    network: Option<Ipv4Network>,
    session_pin: Option<&str>,
    entropy: impl FnOnce(&mut [u8; 16]) -> io::Result<()>,
) -> Result<Prepared> {
    if let Some(pin) = session_pin {
        validate_session_image(bundle, layout, pin)?;
        ensure!(
            network.is_some(),
            "session channel requires explicit network preparation"
        );
    }
    ctx.check()?;
    ensure!(
        cfg!(all(
            any(target_os = "linux", target_os = "macos"),
            any(target_arch = "x86_64", target_arch = "aarch64")
        )),
        "guest launch plan supports Linux and macOS on amd64 or arm64 only"
    );
    ensure!(
        valid_hash(&intent.fence)
            && intent.operation == 1
            && intent.action == Action::Acquire
            && intent.lease.is_empty(),
        "guest preparation requires persisted acquire intent"
    );
    check_private_directory(parent)?;
    // Disk filenames use UTF-8 JSON. Do not redirect a socket or disk to a lossy alias.
    ensure!(
        parent.to_str().is_some(),
        "invalid private guest directory spelling"
    );
    let emulator = storage::verify(ctx, bundle, &layout.emulator, true, None)?;
    let firmware = storage::verify(ctx, bundle, &layout.firmware, false, None)?;
    ensure!(
        layout.emulator != layout.firmware
            && layout.emulator != layout.base_disk
            && layout.firmware != layout.base_disk,
        "guest asset roles must be distinct"
    );
    let info = bundle.info(&layout.base_disk)?;
    ensure!(
        !info.executable && (72..=MAX_DISK_BYTES).contains(&info.size),
        "invalid guest base image"
    );
    let lease = format!("vm-{}", intent.fence);
    let hostname = format!("guest-{}", &intent.fence[..12]);
    let data = match &network {
        Some(config) => seed::build_with_network(&lease, &hostname, user_data, config)?,
        None => seed::build(&lease, &hostname, user_data)?,
    };
    let (directory, record) = storage::private(parent, |dir| {
        ensure!(
            valid_private_endpoints(dir, session_pin.is_some()),
            "private guest control path exceeds Unix socket limit"
        );
        storage::disk(ctx, dir, bundle, &layout.base_disk, info.size)?;
        storage::seal(&dir.join("seed.iso"), &data)?;
        let mut id = [0u8; 16];
        entropy(&mut id)?;
        id[6] = (id[6] & 15) | 64;
        id[8] = (id[8] & 63) | 128;
        let h = format!("{:032x}", u128::from_be_bytes(id));
        let uuid = format!(
            "{}-{}-{}-{}-{}",
            &h[..8],
            &h[8..12],
            &h[12..16],
            &h[16..20],
            &h[20..]
        );
        let record = Record {
            session_image_sha256: session_pin.unwrap_or_default().into(),
            version: 1,
            intent,
            lease,
            uuid,
            base_sha256: info.sha256,
            seed_sha256: format!("{:x}", Sha256::digest(data)),
        };
        storage::seal(&dir.join("prepared.json"), &serde_json::to_vec(&record)?)?;
        storage::sync(dir)?;
        storage::sync(parent)?;
        ctx.check()?;
        Ok(record)
    })?;
    Ok(Prepared {
        network,
        record,
        directory,
        emulator,
        firmware,
        memory_mib: DEFAULT_MEMORY_MIB,
    })
}

// Only check the deployment boundary. Allocation tables and bootability
// require separate qualification of the operator-reviewed image.
fn validate_disk(h: &[u8], size: i64) -> Result<()> {
    ensure!(
        h.len() >= 72 && &h[..4] == b"QFI\xfb",
        "guest image must be standalone QCOW2"
    );
    let word = |offset: usize| u32::from_be_bytes(h[offset..offset + 4].try_into().unwrap());
    let version = word(4);
    ensure!(matches!(version, 2 | 3), "unsupported QCOW2 version");
    ensure!(
        [8, 12, 16, 32, 60, 64, 68]
            .into_iter()
            .all(|i| word(i) == 0),
        "QCOW2 backing files, encryption and snapshots are unsupported"
    );
    let bits = word(20);
    let bytes = u64::from_be_bytes(h[24..32].try_into()?);
    ensure!(
        (9..=21).contains(&bits) && (1..=MAX_VIRTUAL_DISK_BYTES).contains(&bytes),
        "QCOW2 dimensions exceed bounds"
    );
    if version == 3 {
        ensure!(
            h.len() >= 104 && word(72) == 0 && word(76) == 0 && word(100) == 104,
            "QCOW2 extensions/features unsupported"
        );
    }
    ensure!(size >= 1i64 << bits, "truncated QCOW2 header cluster");
    Ok(())
}
