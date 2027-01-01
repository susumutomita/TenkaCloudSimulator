//! Whether the process of one prepared machine is gone, after a restart of its
//! owner. It only reads the process list of this computer. It never signals a
//! process: the number of a process that ended can belong to another one.
#[cfg(target_os = "macos")]
mod darwin;
#[cfg(target_os = "linux")]
mod linux;

#[cfg(target_os = "macos")]
use darwin::System;
#[cfg(target_os = "linux")]
use linux::System;

use super::{Record, valid_receipt};
use crate::qga::Context;
use anyhow::{Result, ensure};

const HIDDEN: &str = "the processes of this computer are not visible";

/// An error means that nobody knows. The emulator never changes its UUID.
pub fn check_exited(ctx: &Context, record: &Record) -> Result<()> {
    ensure!(valid_receipt(record), "invalid guest receipt");
    ensure!(
        !running(ctx, &System, &record.uuid)?,
        "the process still runs"
    );
    Ok(())
}

/// Asks the system about processes: which there are, what one was started
/// with, and whether one has ended.
trait Processes {
    fn list(&self) -> Result<Vec<u32>>;
    fn arguments(&self, pid: u32) -> Result<Vec<u8>>;
    fn ended(&self, pid: u32) -> bool;
}

fn running(ctx: &Context, processes: &impl Processes, uuid: &str) -> Result<bool> {
    let wanted = format!("\0-uuid\0{uuid}\0");
    let mut visible = false;
    for pid in processes.list()? {
        ctx.check()?;
        let arguments = match processes.arguments(pid) {
            Ok(arguments) => arguments,
            Err(_) if processes.ended(pid) => continue,
            Err(e) => return Err(e),
        };
        visible |= pid == std::process::id();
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

#[test]
#[expect(clippy::disallowed_methods, reason = "a process of its own to find")]
fn finds_a_machine_until_its_process_ends() {
    let ctx = Context::default();
    let uuid = format!("test-{}", std::process::id());
    let found = || running(&ctx, &System, &uuid).unwrap();
    assert!(!found());
    let mut process = std::process::Command::new("/bin/sh")
        .args(["-c", "read line", "sh", "-uuid", &uuid, "end"])
        .stdin(std::process::Stdio::piped())
        .spawn()
        .unwrap();
    assert!(found());
    process.kill().unwrap();
    // The process that nobody has asked about yet counts as ended.
    let end = std::time::Duration::from_millis(5);
    while found() {
        std::thread::sleep(end);
    }
    process.wait().unwrap();
    assert!(!found());
}
