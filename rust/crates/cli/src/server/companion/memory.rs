//! The memory of the container in which the AWS Emulator runs.
use super::engine::{Engine, WAIT};
use std::path::Path;
use tokio::time::timeout;

/// What the emulator needs for the functions of several applications. At its limit it
/// stops to answer, without a message.
const ENOUGH: i64 = 4 << 30;

const LIMITS: &str = "{{.HostConfig.Memory}} {{.HostConfig.MemorySwap}}{{range .NetworkSettings.Ports}}{{range .}} {{.HostPort}}{{end}}{{end}}";

/// The limits of a container.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
struct Limits {
    memory: i64,
    /// Memory and swap together, or -1 for no limit.
    swap: i64,
}

impl Limits {
    /// Reads the answer for a container. Nothing without a limit, or if another
    /// container has this port: the filter of an engine can mean the port inside it.
    fn of(answer: &str, port: &str) -> Option<Self> {
        let mut words = answer.split_whitespace();
        let mut number = || words.next()?.parse::<i64>().ok();
        let (memory, swap) = (number()?, number()?);
        (memory > 0 && words.any(|word| word == port)).then_some(Self { memory, swap })
    }

    /// The engine keeps at least half of its memory for builds and functions.
    fn raised(self, total: i64) -> Option<Self> {
        let memory = ENOUGH.min(total / 2);
        let more = memory - self.memory;
        let swap = self.swap + if self.swap >= self.memory { more } else { 0 };
        (more > 0).then_some(Self { memory, swap })
    }
}

fn mib(bytes: i64) -> i64 {
    bytes >> 20
}

/// Raises the limit if somebody gave the container less. Returns what the operator
/// should know. Without such a container nothing happens.
pub async fn give(emulator: &Path, engine: &Engine) -> Option<String> {
    timeout(WAIT, raise(emulator, engine)).await.ok().flatten()
}

async fn raise(emulator: &Path, engine: &Engine) -> Option<String> {
    // The directory of an emulator has the name of its port.
    let port = emulator.file_name()?.to_str()?;
    let filter = format!("publish={port}");
    let container = engine
        .ask(&["ps", "--quiet", "--no-trunc", "--filter", &filter])
        .await
        .filter(|found| !found.is_empty() && !found.contains(['\n', ' ']))?;
    let asked = ["inspect", "--format", LIMITS, &container];
    let limits = Limits::of(&engine.ask(&asked).await?, port)?;
    let total = engine.ask(&["info", "--format", "{{.MemTotal}}"]).await?;
    let had = mib(limits.memory);
    let Some(next) = limits.raised(total.parse().ok()?) else {
        return (limits.memory < ENOUGH).then(|| format!("The AWS Emulator has only {had} MiB of memory, and the container engine has no more to give. It can stop to answer when many functions run."));
    };
    let (memory, swap) = (next.memory.to_string(), next.swap.to_string());
    let update = [
        "update",
        "--memory",
        &memory,
        "--memory-swap",
        &swap,
        &container,
    ];
    if engine.ask(&update).await.is_none() {
        let short = container.get(..12).unwrap_or(&container);
        return Some(format!(
            "The AWS Emulator has only {had} MiB of memory. At this limit it stops to answer. To raise it: {} update --memory {memory} --memory-swap {swap} {short}",
            engine.command.display()
        ));
    }
    Some(format!(
        "The container of the AWS Emulator had a limit of {had} MiB of memory. It now has {} MiB, until somebody creates it again, because at its limit it stops to answer.",
        mib(next.memory)
    ))
}
