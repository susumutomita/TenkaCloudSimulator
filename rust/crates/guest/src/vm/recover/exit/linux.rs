//! Reads the processes in /proc.
#![allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "native inspection of the process list"
)]
use super::{HIDDEN, Processes};
use anyhow::{Result, ensure};
use std::{
    fs,
    path::{Path, PathBuf},
};

pub(super) struct System;

fn directory(pid: u32) -> PathBuf {
    Path::new("/proc").join(pid.to_string())
}

impl Processes for System {
    fn list(&self) -> Result<Vec<u32>> {
        let mounts = fs::read_to_string("/proc/self/mountinfo")?;
        ensure!(!mounts.contains("hidepid="), HIDDEN);
        let mut pids = Vec::new();
        for entry in fs::read_dir("/proc")? {
            pids.extend(
                entry?
                    .file_name()
                    .to_str()
                    .and_then(|n| n.parse::<u32>().ok()),
            );
        }
        Ok(pids)
    }

    /// Only an ended process and a thread of the kernel have no arguments. Any
    /// other process without them must not count as ended.
    fn arguments(&self, pid: u32) -> Result<Vec<u8>> {
        const KERNEL_THREAD: u64 = 0x0020_0000;
        let arguments = fs::read(directory(pid).join("cmdline"))?;
        if arguments.is_empty() {
            let stat = fs::read_to_string(directory(pid).join("stat"))?;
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

    fn ended(&self, pid: u32) -> bool {
        !directory(pid).exists()
    }
}
