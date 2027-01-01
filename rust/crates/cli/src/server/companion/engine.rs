//! The container engine of this computer.
use std::{
    ffi::OsString,
    path::{Path, PathBuf},
    process::{Output, Stdio},
    time::Duration,
};
use tokio::{process::Command, time::timeout};

/// It is short, because whoever starts the simulator waits for it.
pub const WAIT: Duration = Duration::from_secs(5);

/// What decides which engine this process finds.
#[derive(Clone, Debug, Default)]
pub struct Environment {
    pub path: OsString,
    pub home: OsString,
    /// The home directory of the account.
    pub account: Option<PathBuf>,
    /// The environment names an address or settings for the engine.
    pub named: bool,
}

#[cfg(unix)]
fn account_home() -> Option<PathBuf> {
    use nix::unistd::{Uid, User};
    let user = User::from_uid(Uid::current()).ok().flatten()?;
    Some(user.dir)
}

#[cfg(not(unix))]
fn account_home() -> Option<PathBuf> {
    std::env::home_dir()
}

#[cfg(unix)]
#[expect(clippy::disallowed_methods, reason = "a search for a native command")]
fn is_program(path: &Path) -> bool {
    use std::os::unix::fs::PermissionsExt;
    std::fs::metadata(path).is_ok_and(|m| m.is_file() && m.permissions().mode() & 0o111 != 0)
}

#[cfg(not(unix))]
#[expect(clippy::disallowed_methods, reason = "a search for a native command")]
fn is_program(path: &Path) -> bool {
    std::fs::metadata(path).is_ok_and(|m| m.is_file())
}

impl Environment {
    pub fn current() -> Self {
        let text = |name: &str| std::env::var_os(name).unwrap_or_default();
        Self {
            path: text("PATH"),
            home: text("HOME"),
            account: account_home(),
            named: !text("DOCKER_HOST").is_empty() || !text("DOCKER_CONFIG").is_empty(),
        }
    }

    /// The engine, and its settings if the operator should know where they are. A
    /// program that starts the simulator can give it another home directory. The
    /// engine's own settings, which name its address, are still those of the account.
    #[expect(clippy::disallowed_methods, reason = "a look at the engine's settings")]
    pub fn engine(&self) -> Result<(Engine, Option<PathBuf>), String> {
        let name = format!("docker{}", std::env::consts::EXE_SUFFIX);
        let command = std::env::split_paths(&self.path)
            .map(|directory| directory.join(&name))
            .find(|path| is_program(path))
            .ok_or(r#"exec: "docker": executable file not found in $PATH"#)?;
        if !command.is_absolute() {
            return Err(
                r#"exec: "docker": cannot run executable found relative to current directory"#
                    .into(),
            );
        }
        let settings = self
            .account
            .as_ref()
            .filter(|home| !self.named && home.as_os_str() != self.home)
            .map(|home| home.join(".docker"))
            .filter(|settings| settings.is_dir());
        let engine = Engine {
            command,
            settings: settings.clone(),
        };
        Ok((engine, settings))
    }
}

/// A Docker-compatible command.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Engine {
    pub command: PathBuf,
    pub settings: Option<PathBuf>,
}

impl Engine {
    async fn run(&self, arguments: &[&str]) -> Result<Output, String> {
        let mut command = Command::new(&self.command);
        command
            .args(arguments)
            .stdin(Stdio::null())
            .kill_on_drop(true);
        if let Some(settings) = &self.settings {
            command.env("DOCKER_CONFIG", settings);
        }
        match timeout(WAIT, command.output()).await {
            Ok(done) => done.map_err(|error| error.to_string()),
            Err(_) => Err("context deadline exceeded".into()),
        }
    }

    /// Whether the engine behind the command answers.
    pub async fn answers(&self) -> Result<(), String> {
        let name = self.command.display();
        let asked = ["version", "--format", "{{.Server.Version}}"];
        let done = self.run(&asked).await;
        let done = done.map_err(|reason| format!("{name}: {reason}: "))?;
        if done.status.success() {
            return Ok(());
        }
        let message = [done.stdout, done.stderr].concat();
        let status = match done.status.code() {
            Some(code) => format!("exit status {code}"),
            None => done.status.to_string(), // the signal that ended it
        };
        let message = String::from_utf8_lossy(&message);
        Err(format!("{name}: {status}: {}", message.trim()))
    }

    /// The text that a successful command prints.
    pub async fn ask(&self, arguments: &[&str]) -> Option<String> {
        let done = self.run(arguments).await.ok()?;
        let text = String::from_utf8_lossy(&done.stdout).trim().to_owned();
        done.status.success().then_some(text)
    }
}
