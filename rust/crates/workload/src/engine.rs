//! The command line of a Docker-compatible container engine. Nothing is ever
//! pulled: every image is present before the first container starts.
use std::{
    path::{Path, PathBuf},
    process::Stdio,
    sync::{Arc, Mutex},
    time::Duration,
};
use tokio::{
    io::{AsyncRead, AsyncReadExt},
    process::Command,
    time::timeout,
};

/// How long the engine may take for a small command.
pub const WAIT: Duration = Duration::from_secs(30);

#[derive(Clone, Debug)]
pub struct Engine {
    path: PathBuf,
    settings: Option<PathBuf>,
}

impl Engine {
    /// Accept only the absolute path of a file.
    #[expect(clippy::disallowed_methods, reason = "native command of the operator")]
    pub fn new(path: &str) -> Option<Self> {
        let path = Path::new(path);
        (path.is_absolute() && path.metadata().is_ok_and(|m| m.is_file())).then(|| Self {
            path: path.to_owned(),
            settings: None,
        })
    }

    /// The directory with the engine's own settings, for a program whose HOME is not
    /// that of the account.
    #[must_use]
    pub fn with_settings(mut self, settings: Option<PathBuf>) -> Self {
        self.settings = settings;
        self
    }

    /// A command that ends when nobody waits for it any more.
    pub fn command<S: AsRef<std::ffi::OsStr>>(
        &self,
        arguments: impl IntoIterator<Item = S>,
    ) -> Command {
        let mut command = Command::new(&self.path);
        command
            .args(arguments)
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .kill_on_drop(true);
        if let Some(settings) = &self.settings {
            command.env("DOCKER_CONFIG", settings);
        }
        command
    }

    /// The ID of an image that is present.
    pub async fn local_image(&self, image: &str) -> Result<String, String> {
        let mut command = self.command(["image", "inspect", "--format", "{{.Id}}", image]);
        command.stdout(Stdio::piped()).stderr(Stdio::piped());
        let (ok, id, reason) = match timeout(WAIT, command.output()).await {
            Ok(Ok(out)) => (
                out.status.success(),
                String::from_utf8_lossy(&out.stdout).trim().to_owned(),
                tail(&out.stderr),
            ),
            _ => Default::default(),
        };
        if !ok || !image_id(&id) {
            return Err(format!(
                "the container engine has no local image {}: {reason}",
                tenka_sim_rules::policy::quoted_key(image)
            ));
        }
        Ok(id)
    }
}

/// The name of a network of the engine. The network of the host would expose
/// the services of the host, and "container:" those of another container.
pub fn network(name: &str) -> bool {
    name.len() <= 128
        && name.starts_with(|c: char| c.is_ascii_alphanumeric())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'.' | b'-'))
        && name != "host"
}

fn image_id(id: &str) -> bool {
    id.strip_prefix("sha256:").is_some_and(|digest| {
        digest.len() == 64
            && digest
                .bytes()
                .all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
    })
}

const TAIL: usize = 1024;

/// The end of a stream, for an error message.
pub fn tail(data: &[u8]) -> String {
    String::from_utf8_lossy(&data[data.len().saturating_sub(TAIL)..])
        .trim()
        .to_owned()
}

/// Keeps the end of a stream while it runs.
#[derive(Clone, Debug, Default)]
pub struct Tail(Arc<Mutex<Vec<u8>>>);

impl Tail {
    pub async fn follow(&self, mut stream: impl AsyncRead + Unpin) {
        let mut buffer = [0; 4096];
        while let Ok(n @ 1..) = stream.read(&mut buffer).await {
            let mut kept = self.0.lock().unwrap_or_else(|e| e.into_inner());
            kept.extend_from_slice(&buffer[..n]);
            let extra = kept.len().saturating_sub(TAIL);
            kept.drain(..extra);
        }
    }

    pub fn text(&self) -> String {
        tail(&self.0.lock().unwrap_or_else(|e| e.into_inner()))
    }
}
