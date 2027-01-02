//! A container has no way to reach the simulator except the standard streams
//! of its main process. The agent in the container runs the scripts, writes
//! the files and carries the connections of the container's loopback listeners
//! over them.
mod carry;
pub mod frame;

use crate::{
    engine::Tail,
    failure::{Failure, Result},
    service::Target,
};
use frame::{Config, Environment, FileHead, Script, encode};
use std::{
    collections::HashMap,
    process::Stdio,
    sync::{Arc, Mutex, MutexGuard},
    time::Duration,
};
use tokio::{
    io::AsyncWriteExt,
    process::{Child, ChildStdin, ChildStdout, Command},
    sync::{Notify, mpsc, oneshot, watch},
};

/// The program that the main process of a container runs with node.
pub const SOURCE: &str = include_str!("../../../../../internal/aws/build_agent.cjs");
/// The certificate authorities that a program in the container trusts.
pub const BUNDLE: &str = "/codebuild/ca-bundle.pem";
const START: Duration = Duration::from_secs(60);

pub use tenka_sim_catalog_compute::codebuild::ports::File;

pub type Written<'a> = std::pin::Pin<Box<dyn Future<Output = ()> + Send + 'a>>;

/// Takes what the scripts print. The agent waits for it, so a container
/// cannot print faster than its output is stored.
pub trait Output: Send + Sync {
    fn write<'a>(&'a self, data: &'a [u8]) -> Written<'a>;
}

#[derive(Default)]
struct Ask {
    reply: Option<oneshot::Sender<(Vec<u8>, Vec<u8>)>>,
    /// The output of a script that has its own shell.
    captured: Option<Vec<u8>>,
}

#[derive(Default)]
struct Table {
    next: u32,
    asks: HashMap<u32, Ask>,
    connections: HashMap<u32, carry::Connection>,
    closed: bool,
}

struct Shared {
    outgoing: mpsc::Sender<Vec<u8>>,
    table: Mutex<Table>,
    targets: Vec<Target>,
}

struct Lost;

impl Shared {
    fn table(&self) -> MutexGuard<'_, Table> {
        self.table.lock().unwrap_or_else(|e| e.into_inner())
    }

    async fn send(&self, id: u32, kind: u8, parts: &[&[u8]]) -> Result<(), Lost> {
        let frame = encode(id, kind, parts);
        self.outgoing.send(frame).await.map_err(|_| Lost)
    }

    fn end_connections(&self) {
        let mut table = self.table();
        table.closed = true;
        for (_, connection) in table.connections.drain() {
            connection.end();
        }
    }
}

/// One container. Its main process ends with its input.
pub struct Agent {
    shared: Arc<Shared>,
    errors: Tail,
    input: Arc<watch::Sender<bool>>,
    kill: Arc<Notify>,
    done: watch::Receiver<bool>,
}

impl Drop for Agent {
    fn drop(&mut self) {
        self.close();
    }
}

/// Forgets a request when nobody waits for its answer any more.
struct Asked<'a>(&'a Shared, u32);
impl Drop for Asked<'_> {
    fn drop(&mut self) {
        self.0.table().asks.remove(&self.1);
    }
}

impl Agent {
    /// Run the process of the engine that holds the container.
    pub fn start(
        mut command: Command,
        output: Arc<dyn Output>,
        targets: Vec<Target>,
    ) -> Result<Self> {
        command
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            // `close` and the engine end it. The engine removes the container.
            .kill_on_drop(false);
        let Ok(mut child) = command.spawn() else {
            return Err("the container engine does not start".into());
        };
        let (Some(stdin), Some(stdout), Some(stderr)) =
            (child.stdin.take(), child.stdout.take(), child.stderr.take())
        else {
            return Err("the container engine does not start".into());
        };
        let (outgoing, frames) = mpsc::channel(16);
        let shared = Arc::new(Shared {
            outgoing,
            table: Mutex::default(),
            targets,
        });
        let (input, kill) = (Arc::new(watch::Sender::new(false)), Arc::new(Notify::new()));
        let (ended, done) = watch::channel(false);
        let errors = Tail::default();
        tokio::spawn(write(stdin, frames, input.subscribe()));
        let process = Process {
            shared: shared.clone(),
            output,
            child,
            input: input.clone(),
            kill: kill.clone(),
        };
        let tail = errors.clone();
        tokio::spawn(async move {
            let errors = tokio::spawn(async move { tail.follow(stderr).await });
            process.run(stdout).await;
            let _ = errors.await;
            ended.send_replace(true);
        });
        Ok(Self {
            shared,
            errors,
            input,
            kill,
            done,
        })
    }

    /// Send one request and wait for its reply, and for what the script of the
    /// request printed if `capture` asks for it.
    async fn ask(&self, kind: u8, capture: bool, parts: &[&[u8]]) -> Result<(Vec<u8>, Vec<u8>)> {
        let (reply, answer) = oneshot::channel();
        let asked = {
            let mut table = self.shared.table();
            table.next = table.next.wrapping_add(1);
            let id = table.next;
            table.asks.insert(
                id,
                Ask {
                    reply: Some(reply),
                    captured: capture.then(Vec::new),
                },
            );
            Asked(&self.shared, id)
        };
        // A failed write means that the container ends.
        let _ = self.shared.send(asked.1, kind, parts).await;
        let mut done = self.done.clone();
        tokio::select! {
            biased;
            Ok(answer) = answer => Ok(answer),
            _ = done.wait_for(|done| *done) => {
                let mut reason = self.errors.text();
                if reason.is_empty() {
                    reason = "no message".into();
                }
                Err(Failure::client(format!("the build container ended: {reason}")))
            }
        }
    }

    /// Open the listeners. The container chooses a port for zero. `browser` is
    /// the certificate database of browsers in Base64, or empty.
    pub async fn configure(&self, ports: &[u16], ca: &str, browser: String) -> Result<Vec<u16>> {
        let config = json(&Config { ports, ca, browser })?;
        let parts: [&[u8]; 1] = [&config];
        let ask = self.ask(b'c', false, &parts);
        let Ok(answer) = tokio::time::timeout(START, ask).await else {
            return Err("the build container does not start".into());
        };
        serde_json::from_slice::<Vec<u16>>(&answer?.0)
            .ok()
            .filter(|open| open.len() == ports.len())
            .ok_or_else(|| "the build container gave an invalid answer".into())
    }

    /// Write files and directories. Only the last one has an answer, and the
    /// container ends when it cannot write an earlier one.
    pub async fn place(&self, files: &[File]) -> Result<()> {
        for (i, file) in files.iter().enumerate() {
            let head = json(&FileHead {
                path: &file.path,
                mode: file.mode,
                directory: file.directory,
            })?;
            let length = (head.len() as u32).to_be_bytes();
            let parts: [&[u8]; 3] = [&length, &head, &file.data];
            if i + 1 < files.len() {
                let _ = self.shared.send(0, b'f', &parts).await;
            } else {
                self.ask(b'f', false, &parts).await?;
            }
        }
        Ok(())
    }

    /// Run a script in the shell that all these scripts share. An environment
    /// starts a new one, and so does the first script after one that ended it.
    pub async fn share(&self, shell: &str, script: &str, env: Option<&Environment>) -> Result<i32> {
        let request = json(&Script { shell, script, env })?;
        status(&self.ask(b's', false, &[&request]).await?.0)
    }

    /// Run a script in a shell of its own. Returns its output if `capture` asks
    /// for it. The other output goes to the log.
    pub async fn run(
        &self,
        shell: &str,
        script: &str,
        env: Option<&Environment>,
        capture: bool,
    ) -> Result<(i32, Vec<u8>)> {
        let request = json(&Script { shell, script, env })?;
        let (code, output) = self.ask(b'x', capture, &[&request]).await?;
        Ok((status(&code)?, output))
    }

    /// Lead names and ports of the container to a target from now on.
    pub async fn serve(&self, addresses: &[String], target: usize) {
        if let Ok(places) = json(&frame::Places::new(addresses, target)) {
            let _ = self.shared.send(0, b'h', &[&places]).await;
        }
    }

    /// End the input of the container, which ends its main process.
    pub fn close(&self) {
        self.shared.end_connections();
        self.input.send_replace(true);
    }

    /// What the engine last said about the container.
    pub fn reason(&self) -> String {
        self.errors.text()
    }

    pub fn ended(&self) -> bool {
        *self.done.borrow()
    }

    /// Wait until the process of the engine has ended.
    pub async fn wait(&self) {
        let _ = self.done.clone().wait_for(|done| *done).await;
    }

    pub fn kill(&self) {
        self.kill.notify_one();
    }
}

fn json(value: &impl serde::Serialize) -> Result<Vec<u8>> {
    serde_json::to_vec(value).map_err(|e| e.to_string().into())
}

fn status(answer: &[u8]) -> Result<i32> {
    std::str::from_utf8(answer)
        .ok()
        .and_then(|text| text.parse().ok())
        .ok_or_else(|| "the build container gave an invalid exit status".into())
}

async fn write(
    mut stdin: ChildStdin,
    mut frames: mpsc::Receiver<Vec<u8>>,
    mut closed: watch::Receiver<bool>,
) {
    let write = async {
        while let Some(frame) = frames.recv().await {
            if stdin.write_all(&frame).await.is_err() || stdin.flush().await.is_err() {
                return;
            }
        }
    };
    tokio::select! {
        biased;
        _ = closed.wait_for(|closed| *closed) => {}
        () = write => {}
    }
}

struct Process {
    shared: Arc<Shared>,
    output: Arc<dyn Output>,
    child: Child,
    input: Arc<watch::Sender<bool>>,
    kill: Arc<Notify>,
}

impl Process {
    async fn run(mut self, mut stdout: ChildStdout) {
        let end = async {
            while let Some(frame) = frame::read(&mut stdout).await {
                if !self.receive(frame).await {
                    break;
                }
            }
            self.input.send_replace(true);
            let _ = tokio::io::copy(&mut stdout, &mut tokio::io::sink()).await;
        };
        tokio::select! {
            () = end => {}
            () = self.kill.notified() => { let _ = self.child.start_kill(); }
        }
        tokio::select! {
            _ = self.child.wait() => {}
            () = self.kill.notified() => {
                let _ = self.child.start_kill();
                let _ = self.child.wait().await;
            }
        }
        self.input.send_replace(true);
        self.shared.end_connections();
    }

    /// Returns false for a frame that no agent sends.
    async fn receive(&self, frame: frame::Frame) -> bool {
        let frame::Frame { id, kind, data } = frame;
        match kind {
            b'c' | b'f' | b'x' => {
                let mut table = self.shared.table();
                // Nobody asked, or the answer came twice.
                if let Some(ask) = table.asks.get_mut(&id)
                    && let Some(reply) = ask.reply.take()
                {
                    let _ = reply.send((data, ask.captured.take().unwrap_or_default()));
                }
            }
            b'p' => {
                if let Some(ask) = self.shared.table().asks.get_mut(&id)
                    && let Some(captured) = &mut ask.captured
                {
                    captured.extend_from_slice(&data);
                    return true;
                }
                self.output.write(&data).await;
            }
            b'q' => self.output.write(&data).await,
            b'o' => {
                let [target] = data[..] else { return false };
                let Some(target) = self.shared.targets.get(usize::from(target)) else {
                    return false;
                };
                carry::connect(&self.shared, id, target.clone());
            }
            b'd' | b'e' => {
                let queue = self.shared.table().connections.get(&id).map(|c| c.queue());
                if let Some(queue) = queue {
                    let _ = queue.send((kind == b'd').then_some(data)).await;
                }
            }
            b'z' => {
                if let Some(connection) = self.shared.table().connections.remove(&id) {
                    connection.end();
                }
            }
            _ => return false,
        }
        true
    }
}
