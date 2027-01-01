//! Whether the process of one prepared machine is gone, after a restart of its
//! owner. It only reads the process list of this computer. It never signals a
//! process: the number of a process that ended can belong to another one.
#![allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "native inspection of the process list"
)]
use super::{Record, valid_receipt};
use crate::qga::Context;
use anyhow::{Result, ensure};

/// An error means that nobody knows. The emulator never changes its UUID.
pub fn check_exited(ctx: &Context, record: &Record) -> Result<()> {
    ensure!(valid_receipt(record), "invalid guest receipt");
    ensure!(!running(ctx, &record.uuid)?, "the process still runs");
    Ok(())
}

#[cfg(target_os = "linux")]
fn running(ctx: &Context, uuid: &str) -> Result<bool> {
    use std::{fs, io, path::Path};
    const HIDDEN: &str = "the processes of this computer are not visible";
    let mounts = fs::read_to_string("/proc/self/mountinfo")?;
    ensure!(!mounts.contains("hidepid="), HIDDEN);
    let wanted = format!("\0-uuid\0{uuid}\0");
    let own = std::process::id().to_string();
    let mut visible = false;
    for entry in fs::read_dir("/proc")? {
        ctx.check()?;
        let name = entry?.file_name();
        let Some(pid) = name
            .to_str()
            .filter(|n| n.bytes().all(|b| b.is_ascii_digit()))
        else {
            continue;
        };
        let directory = Path::new("/proc").join(pid);
        let arguments = match arguments(&directory) {
            Ok(arguments) => arguments,
            Err(_) if !directory.exists() => continue,
            Err(e) => return Err(io::Error::other(e).into()),
        };
        visible |= pid == own;
        if arguments
            .windows(wanted.len())
            .any(|w| w == wanted.as_bytes())
        {
            return Ok(true);
        }
    }
    ensure!(visible, HIDDEN);
    Ok(false)
}

/// Only an ended process and a thread of the kernel have no arguments. Any
/// other process without them must not count as ended.
#[cfg(target_os = "linux")]
fn arguments(directory: &std::path::Path) -> Result<Vec<u8>> {
    const KERNEL_THREAD: u64 = 0x0020_0000;
    let arguments = std::fs::read(directory.join("cmdline"))?;
    if arguments.is_empty() {
        let stat = std::fs::read_to_string(directory.join("stat"))?;
        let fields: Vec<_> = stat
            .rsplit_once(')')
            .map_or("", |(_, rest)| rest)
            .split_ascii_whitespace()
            .collect();
        let flags = fields.get(6).and_then(|f| f.parse::<u64>().ok());
        ensure!(
            fields.first() == Some(&"Z") || flags.is_some_and(|f| f & KERNEL_THREAD != 0),
            "a process hides its arguments"
        );
    }
    Ok(arguments)
}

#[cfg(not(target_os = "linux"))]
fn running(_: &Context, _: &str) -> Result<bool> {
    anyhow::bail!("the processes of this computer cannot be listed")
}
