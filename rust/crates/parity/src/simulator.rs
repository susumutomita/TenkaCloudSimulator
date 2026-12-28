//! Read only the two instances started here. The Go process binds its own free
//! port and prints the endpoint after it has created the private token file.
use std::collections::BTreeSet;
use std::fs::{self, File};
use std::io::BufReader;
use std::path::Path;
use std::process::{Child, Command, Stdio};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::thread;
use std::time::{Duration, Instant};

use anyhow::{Context, Result, ensure};
use rusqlite::{Connection, OpenFlags};
use rustix::process::{Pid, Signal, kill_process};
use serde_json::Value;
use signal_hook::consts::{SIGHUP, SIGINT, SIGTERM};

const OPTIONAL: &[&str] = &[
    "--enable-sakura-disks",
    "--enable-sakura-server-console",
    "--sakura-owner",
    "simulator-admin",
    "--sakura-project",
    "local-project",
    "--sakura-environment",
    "local-env",
    "--sakura-zone",
    "is1a",
    "--enable-license-manager",
    "--enable-telco-automation",
    "--enable-firebase-storage",
];

pub struct Snapshot {
    pub capabilities: Value,
    pub optional: Value,
    pub gcp: Value,
    pub azure: Value,
    pub tables: BTreeSet<String>,
    pub triggers: BTreeSet<String>,
    pub help: String,
    pub delegation: String,
}

// On a failed request, timeout or interruption, also reap the child before
// dropping its directory. Never look up processes by name or port.
struct Process(Child);

impl Drop for Process {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

impl Process {
    fn wait_for<T>(
        &mut self,
        interrupted: &AtomicBool,
        mut poll: impl FnMut(&mut Child) -> Result<Option<T>>,
    ) -> Result<T> {
        let deadline = Instant::now() + Duration::from_secs(60);
        loop {
            ensure!(!interrupted.load(Ordering::Relaxed), "interrupted");
            if let Some(value) = poll(&mut self.0)? {
                return Ok(value);
            }
            ensure!(Instant::now() < deadline, "simulator timed out");
            thread::sleep(Duration::from_millis(50));
        }
    }

    fn finish(&mut self, interrupted: &AtomicBool) -> Result<()> {
        let status = self.wait_for(interrupted, |child| Ok(child.try_wait()?))?;
        ensure!(status.success(), "simulator exited with {status}");
        Ok(())
    }
}

struct Simulator<'a> {
    binary: &'a Path,
    interrupted: Arc<AtomicBool>,
    http: ureq::Agent,
}

impl Simulator<'_> {
    fn command(&self, dir: &Path) -> Command {
        let mut cmd = Command::new(self.binary);
        cmd.current_dir(dir).stdin(Stdio::null());
        cmd
    }

    fn output(&self, args: &[&str]) -> Result<String> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("output");
        // Go's flag package prints --help on stderr.
        let output = File::create(&path)?;
        let mut process = Process(
            self.command(dir.path())
                .args(args)
                .stderr(output.try_clone()?)
                .stdout(output)
                .spawn()?,
        );
        process
            .finish(&self.interrupted)
            .with_context(|| args[0].to_owned())?;
        Ok(fs::read_to_string(path)?)
    }

    fn read<const N: usize>(
        &self,
        dir: &Path,
        options: &[&str],
        paths: [&str; N],
    ) -> Result<[Value; N]> {
        let log = dir.join("startup");
        let mut process = Process(
            self.command(dir)
                .args([
                    "--listen",
                    "127.0.0.1:0",
                    "--state",
                    "state.db",
                    "--token-file",
                    "token",
                ])
                .args(options)
                .stdout(File::create(&log)?)
                .spawn()?,
        );
        let port = process.wait_for(&self.interrupted, |child| {
            if let Some(status) = child.try_wait()? {
                anyhow::bail!("simulator exited during startup ({status})");
            }
            let text = fs::read_to_string(&log)?;
            let port = text
                .lines()
                .find_map(|line| line.strip_prefix("AWS simulation endpoint http://127.0.0.1:"));
            Ok(port.map(str::parse::<u16>).transpose()?)
        })?;
        let token = fs::read_to_string(dir.join("token"))?;
        let mut results = [const { Value::Null }; N];
        for (path, result) in paths.into_iter().zip(&mut results) {
            ensure!(!self.interrupted.load(Ordering::Relaxed), "interrupted");
            let response = self
                .http
                .get(format!("http://127.0.0.1:{port}/_simulator/v1/{path}"))
                .header("X-Simulator-Token", token.trim())
                .call()
                .with_context(|| format!("GET {path}"))?;
            ensure!(
                response.status() == 200,
                "GET {path}: {}",
                response.status()
            );
            *result = serde_json::from_reader(BufReader::new(response.into_body().into_reader()))
                .with_context(|| format!("GET {path}"))?;
        }
        // Let Go flush and close SQLite before reading the schema.
        kill_process(Pid::from_child(&process.0), Signal::TERM)?;
        process.finish(&self.interrupted)?;
        Ok(results)
    }
}

pub fn describe(binary: &Path) -> Result<Snapshot> {
    let interrupted = Arc::new(AtomicBool::new(false));
    for signal in [SIGINT, SIGTERM, SIGHUP] {
        signal_hook::flag::register(signal, interrupted.clone())?;
    }
    let http = ureq::Agent::config_builder()
        .proxy(None)
        .max_redirects(0)
        .timeout_global(Some(Duration::from_secs(30)))
        .build()
        .into();
    let simulator = Simulator {
        binary,
        interrupted,
        http,
    };
    let dir = tempfile::tempdir()?;
    let [capabilities, gcp, azure] = simulator.read(
        dir.path(),
        &[],
        ["capabilities", "catalog/gcp", "catalog/azure"],
    )?;
    let [optional] = simulator.read(tempfile::tempdir()?.path(), OPTIONAL, ["capabilities"])?;
    let db = Connection::open_with_flags(
        dir.path().join("state.db"),
        OpenFlags::SQLITE_OPEN_READ_ONLY,
    )?;
    let mut query =
        db.prepare("SELECT name FROM sqlite_master WHERE type = ?1 AND name != 'sqlite_sequence'")?;
    let mut names = |kind: &str| {
        query
            .query_map([kind], |row| row.get(0))?
            .collect::<rusqlite::Result<_>>()
    };
    Ok(Snapshot {
        capabilities,
        optional,
        gcp,
        azure,
        tables: names("table")?,
        triggers: names("trigger")?,
        help: simulator.output(&["--help"])?,
        delegation: simulator.output(&["--print-aws-delegation", "--aws-emulator-dir", "."])?,
    })
}

#[test]
fn interrupted_startup_reaps_the_child() -> Result<()> {
    use rustix::io::Errno;
    use rustix::process::{WaitOptions, waitpid};

    let mut process = Process(Command::new("sleep").arg("10").spawn()?);
    let pid = Pid::from_child(&process.0);
    assert!(process.finish(&AtomicBool::new(true)).is_err());
    drop(process);
    // A still running child and an unreaped exit would both be visible to waitpid.
    assert!(matches!(
        waitpid(Some(pid), WaitOptions::NOHANG),
        Err(Errno::CHILD)
    ));
    Ok(())
}
