//! Native Linux child only. An operator's existing emulator never has this owner.
use anyhow::{Context, Result, bail, ensure};
use rustix::process::{Pid, Signal, kill_process};
use std::{
    ffi::OsStr,
    net::Ipv4Addr,
    os::unix::fs::PermissionsExt,
    path::{Path, PathBuf},
    process::{Child, Command, Stdio},
    time::Duration,
};
use tempfile::TempDir;
use tokio::time::{sleep, timeout};

pub mod settings;

#[expect(
    clippy::disallowed_methods,
    reason = "native PATH lookup before version approval"
)]
pub fn discover(path: &OsStr, standard: &Path) -> Result<PathBuf> {
    std::env::split_paths(path)
        .map(|dir| dir.join("aws-emulator"))
        .chain([standard.to_owned()])
        .find(|p| p.is_absolute() && p.metadata().is_ok_and(|m| m.is_file() && m.permissions().mode() & 0o111 != 0))
        .context("aws-emulator not found. Install the approved local binary on PATH or turn off --official")
}

pub struct Official {
    child: Child,
    _home: TempDir,
    directory: PathBuf,
}

impl Official {
    /// The caller approves the executable version and probes the dedicated
    /// profile with its pinned certificate. A listening port alone is not ready.
    pub async fn start(
        binary: &Path,
        wait: Duration,
        mut healthy: impl AsyncFnMut(&Path) -> Result<bool>,
    ) -> Result<Self> {
        ensure!(binary.is_absolute(), "use an absolute path to aws-emulator");
        let home = tempfile::Builder::new()
            .permissions(std::fs::Permissions::from_mode(0o700))
            .tempdir()?;
        let port = tokio::net::TcpListener::bind((Ipv4Addr::LOCALHOST, 0))
            .await?
            .local_addr()?
            .port()
            .to_string();
        let directory = home.path().join(".aws/emulator").join(&port);
        let child = Command::new(binary)
            .env_clear()
            .env("HOME", home.path())
            .env("EMULATOR_TELEMETRY", "off")
            .current_dir(home.path())
            .args(["-b", "127.0.0.1", "-p", &port, "--telemetry", "off"])
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .with_context(|| {
                format!(
                    "cannot start {}. Check the installed Linux executable and its permissions",
                    binary.display()
                )
            })?;
        let mut owner = Self {
            child,
            _home: home,
            directory,
        };
        timeout(wait, async {
            loop {
                owner.check()?;
                if healthy(&owner.directory).await? {
                    return owner.check();
                }
                sleep(Duration::from_millis(50)).await;
            }
        }).await.context("aws-emulator did not become healthy. Check the local installation and loopback listener")??;
        Ok(owner)
    }

    pub fn directory(&self) -> &Path {
        &self.directory
    }

    pub fn check(&mut self) -> Result<()> {
        if let Some(status) = self.child.try_wait()? {
            bail!(
                "aws-emulator exited ({status}). Check the installed version and local resources"
            );
        }
        Ok(())
    }

    pub async fn stop(mut self, grace: Duration) -> Result<()> {
        if self.child.try_wait()?.is_none() {
            kill_process(Pid::from_child(&self.child), Signal::TERM)?;
            if timeout(grace, async {
                while self.child.try_wait()?.is_none() {
                    sleep(Duration::from_millis(20)).await;
                }
                std::io::Result::Ok(())
            })
            .await
            .ok()
            .transpose()?
            .is_none()
            {
                self.child.kill()?;
                self.child.wait()?;
            }
        }
        Ok(())
    }
}

impl Drop for Official {
    fn drop(&mut self) {
        // Also reap on startup error or cancellation of either future.
        if !matches!(self.child.try_wait(), Ok(Some(_))) {
            let _ = self.child.kill();
            let _ = self.child.wait();
        }
    }
}

#[cfg(test)]
mod tests;
