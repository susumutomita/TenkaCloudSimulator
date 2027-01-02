//! The images of the simulator's own Dockerfile. The engine builds each one
//! once and keeps it for the next start.
use crate::engine::{Engine, Tail};
use sha2::{Digest, Sha256};
use std::{
    fmt::Write,
    process::{ExitStatus, Stdio},
    sync::{Arc, Mutex},
    time::Duration,
};
use tokio::{io::AsyncWriteExt, sync::watch, time::Instant};

const DOCKERFILE: &str = include_str!("../../../../internal/aws/images/Dockerfile");
/// The target for each group of CodeBuild images. Their build commands expect
/// the package manager of the group.
pub const TARGETS: [(&str, &str); 2] = [
    ("aws/codebuild/*", "build"),
    ("aws/codebuild/amazonlinux*", "build-amazonlinux"),
];
/// For downloads on a slow connection.
const TIME: Duration = Duration::from_secs(20 * 60);

/// Gets the lines that tell the operator how far an image is.
pub type Progress = Arc<dyn Fn(&str) + Send + Sync>;

fn stopwatch(time: Duration) -> String {
    let seconds = time.as_secs();
    format!("{}:{:02}", seconds / 60, seconds % 60)
}

/// The name of an image. It names the content of the Dockerfile, so a new
/// release of the simulator builds its own image.
pub fn tag(target: &str) -> String {
    let digest = Sha256::digest(DOCKERFILE);
    digest[..6].iter().fold(
        format!("tenkacloud-simulator/aws-{target}:"),
        |mut tag, byte| {
            let _ = write!(tag, "{byte:02x}");
            tag
        },
    )
}

fn reason(status: ExitStatus) -> String {
    match status.code() {
        Some(code) => format!("exit status {code}"),
        None => status.to_string(), // the signal that ended it
    }
}

/// Build an image unless the engine has it. Returns its name.
pub async fn build(engine: &Engine, target: &str, progress: &Progress) -> Result<String, String> {
    let tag = tag(target);
    if engine.local_image(&tag).await.is_ok() {
        return Ok(tag);
    }
    progress(&format!(
        "Building the container image {tag}. This happens once and can take some minutes."
    ));
    let start = Instant::now();
    let mut command = engine.command(["build", "--target", target, "--tag", &tag, "-"]);
    command
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    let output = Tail::default();
    let run = async {
        let mut child = command.spawn().map_err(|error| error.to_string())?;
        let (stdin, stdout, stderr) =
            (child.stdin.take(), child.stdout.take(), child.stderr.take());
        let follow = async {
            tokio::join!(
                async {
                    if let Some(mut stdin) = stdin {
                        // An engine that ends early tells the reason itself.
                        let _ = stdin.write_all(DOCKERFILE.as_bytes()).await;
                    }
                },
                async {
                    if let Some(stdout) = stdout {
                        output.follow(stdout).await;
                    }
                },
                async {
                    if let Some(stderr) = stderr {
                        output.follow(stderr).await;
                    }
                },
            )
        };
        tokio::pin!(follow);
        let status = tokio::select! {
            _ = &mut follow => child.wait().await,
            status = child.wait() => {
                // A program that the engine started can keep its output open.
                let _ = tokio::time::timeout(Duration::from_secs(5), follow).await;
                status
            }
        };
        match status {
            Ok(status) if status.success() => Ok(()),
            Ok(status) => Err(reason(status)),
            Err(error) => Err(error.to_string()),
        }
    };
    let result = tokio::time::timeout(TIME, run)
        .await
        .unwrap_or_else(|_| Err("context deadline exceeded".into()));
    let time = stopwatch(start.elapsed());
    match result {
        Ok(()) => {
            progress(&format!("The container image {tag} is ready after {time}."));
            Ok(tag)
        }
        Err(error) => {
            progress(&format!(
                "The container image {tag} could not be built after {time}. The build or function that needs it tells the reason."
            ));
            Err(format!(
                "the container engine cannot build the image {tag}: {error}: {}",
                output.text()
            ))
        }
    }
}

type Attempt = watch::Receiver<Option<Result<String, String>>>;

/// An image that is built while the simulator already serves. The first
/// container that needs it waits. A build that failed runs again for the next
/// container.
pub struct Later {
    engine: Engine,
    target: &'static str,
    progress: Progress,
    attempt: Mutex<Option<Attempt>>,
}

impl Later {
    pub fn start(engine: Engine, target: &'static str, progress: Progress) -> Arc<Self> {
        let image = Arc::new(Self {
            engine,
            target,
            progress,
            attempt: Mutex::new(None),
        });
        image.attempt();
        image
    }

    fn attempt(&self) -> Attempt {
        let mut known = crate::log::lock(&self.attempt);
        if let Some(attempt) = &*known {
            // An attempt whose task is gone without a result counts as failed.
            let open = attempt.has_changed().is_ok();
            let usable = match &*attempt.borrow() {
                None => open,
                Some(result) => result.is_ok(),
            };
            if usable {
                return attempt.clone();
            }
        }
        let (done, attempt) = watch::channel(None);
        let (engine, target) = (self.engine.clone(), self.target);
        let progress = self.progress.clone();
        tokio::spawn(async move {
            let result = match build(&engine, target, &progress).await {
                Ok(tag) => engine.local_image(&tag).await,
                Err(reason) => Err(reason),
            };
            done.send_replace(Some(result));
        });
        *known = Some(attempt.clone());
        attempt
    }

    /// The ID of the image.
    pub async fn wait(&self) -> Result<String, String> {
        let mut attempt = self.attempt();
        let result = attempt.wait_for(Option::is_some).await;
        result
            .ok()
            .and_then(|result| result.clone())
            .unwrap_or_else(|| Err("the simulator stops".into()))
    }
}
