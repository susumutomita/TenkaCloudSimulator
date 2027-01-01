//! One execution environment of a function. It consists of two containers. The agent
//! holds the network and the process namespace and connects them to the simulator. The
//! function's own container joins both, so that it ends with the agent, even if the
//! simulator is killed.
use super::{
    command,
    containers::{Containers, Limited},
    fault::{Fault, Log, exit_fault, exit_status},
    hosted::{Hosted, Invocation},
    names::{self, Named},
    pool::{AGE, Tenant},
    runtime::{MAX_EXTENSIONS, Runtime, random_id},
};
use crate::{
    clock::{self, Ctx},
    grants::Loan,
    ports::{Image, Principal},
};
use std::{
    io::{Read, Write},
    path::{Component, Path},
    process::Stdio,
    sync::{
        Arc, Mutex, MutexGuard, OnceLock, PoisonError,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};
use tenka_sim_workload::{
    agent::{Agent, Output, SOURCE, Written},
    service::Target,
};
use tokio::{
    io::{AsyncRead, AsyncReadExt},
    sync::watch,
};

/// How long an answer waits for the output that belongs to it.
pub const GRACE: Duration = Duration::from_millis(100);
/// How long a process waits for one that ended with it.
const LAST: Duration = Duration::from_secs(1);
/// The image chooses the size of its extensions.
const EXTENSIONS: u64 = 2 << 30;

#[derive(Default)]
struct Parts {
    agent: Option<Arc<Agent>>,
    /// The credentials of the function.
    loan: Option<Loan>,
    /// Each tells that the runtime knows about the end of a process.
    processes: Vec<watch::Receiver<bool>>,
}

pub struct Environment {
    pub function: Arc<Hosted>,
    session: String,
    /// The one that started it.
    event: Arc<Invocation>,
    pub name: String,
    pub runtime: Arc<Runtime>,
    pub log: Arc<Log>,
    /// True after the start, whatever its result.
    pub started: watch::Sender<bool>,
    /// Why it did not start.
    pub fault: OnceLock<Fault>,
    closing: Arc<AtomicBool>,
    parts: Mutex<Parts>,
}

impl Tenant for Environment {
    fn failed(&self) -> bool {
        self.runtime.failed()
    }
}

/// The agent itself has nothing to say.
struct Discard;
impl Output for Discard {
    fn write<'a>(&'a self, _: &'a [u8]) -> Written<'a> {
        Box::pin(async {})
    }
}

/// A process of the engine that lasts as long as the environment.
enum Watched {
    Main,
    /// The end of the runtime ends its extensions, and is the reason.
    Extension(String, watch::Receiver<bool>),
}

async fn follow(stream: Option<impl AsyncRead + Unpin>, log: &Log) {
    let Some(mut stream) = stream else { return };
    let mut buffer = [0; 8192];
    while let Ok(length @ 1..) = stream.read(&mut buffer).await {
        log.write(&buffer[..length]);
    }
}

/// The names of the external extensions in the archive of their directory.
fn extensions(archive: impl Read) -> Result<Vec<String>, String> {
    const DAMAGED: &str = "the container engine cannot read the extensions of the image";
    let mut names = Vec::new();
    let mut archive = tar::Archive::new(archive.take(EXTENSIONS));
    for entry in archive.entries().map_err(|_| DAMAGED)? {
        let entry = entry.map_err(|_| DAMAGED)?;
        let path = entry.path().map_err(|_| DAMAGED)?;
        let parts: Vec<_> = path
            .components()
            .filter(|part| *part != Component::CurDir)
            .collect();
        let [Component::Normal(directory), Component::Normal(name)] = parts[..] else {
            continue;
        };
        let kind = entry.header().entry_type();
        let mode = entry.header().mode().unwrap_or_default();
        let runs = kind.is_symlink() || !kind.is_dir() && mode & 0o111 != 0;
        if directory == Path::new("extensions") && runs {
            names.push(name.to_string_lossy().into_owned());
        }
        if names.len() > MAX_EXTENSIONS {
            return Err(format!(
                "the image has more than {MAX_EXTENSIONS} extensions"
            ));
        }
    }
    if archive.into_inner().limit() == 0 {
        return Err(DAMAGED.into());
    }
    Ok(names)
}

impl Environment {
    pub fn new(function: Arc<Hosted>, caller: &Principal, event: Arc<Invocation>) -> Self {
        Self {
            runtime: Arc::new(Runtime::new(function.about.clone())),
            function,
            session: format!("{}:{}", caller.id, caller.session),
            event,
            name: format!("tenkacloud-function-{}", random_id()),
            log: Arc::default(),
            started: watch::Sender::new(false),
            fault: OnceLock::new(),
            closing: Arc::default(),
            parts: Mutex::default(),
        }
    }

    fn parts(&self) -> MutexGuard<'_, Parts> {
        self.parts.lock().unwrap_or_else(PoisonError::into_inner)
    }

    fn code(&self) -> String {
        format!("{}-code", self.name)
    }

    /// Returns when the function asks for its first event.
    pub fn start(&self, owner: &Containers, ctx: &Ctx) -> Result<(), Fault> {
        let function = &*self.function;
        let image = owner.image(ctx, function).map_err(Fault::ours)?;
        owner.holds(self, image.digest());
        let agent = owner.agent(ctx).map_err(Fault::ours)?;
        let (line, handler) = command::line(function, image.as_ref())
            .map_err(|reason| Fault::of_request("Runtime.InvalidEntrypoint", reason))?;
        self.runtime.handles(&handler);
        let signer = self.event.signer();
        let issued = owner.emulator.identity(ctx, &function.region, &signer);
        if !issued.is_ok_and(|user| user == self.session) {
            return Err(Fault::ours("the credentials do not belong to the function"));
        }
        let end = clock::now() + AGE + Duration::from_secs(3600);
        self.parts().loan = Some(owner.grants.lend(signer, &self.session, end));
        let (agent, ports) = self.connect(owner, ctx, &agent)?;
        let variables = command::variables(function, &self.event, ports[0], ports[1]);
        if let Err(reason) = self.create(owner, ctx, image.as_ref(), &line, &variables) {
            owner.forget(image.digest()); // Somebody may have removed the copy.
            let reason = format!("the container does not start: {reason}");
            return Err(Fault::ours(reason));
        }
        let extensions = self.extensions(owner, ctx).map_err(Fault::ours)?;
        self.runtime.expect(extensions.len());
        let attach = ["start".into(), "--attach".into(), self.code()];
        let main = self.watch(owner, attach.into(), Watched::Main);
        if !extensions.is_empty() && self.runs(owner, ctx) {
            let mut run = vec!["exec".into(), self.code()];
            run.extend(interpreter(owner, ctx, &agent, image.architecture()));
            for name in extensions {
                let program = [format!("/opt/extensions/{name}")];
                let watched = Watched::Extension(name, main.clone());
                self.watch(owner, [&run[..], &program].concat(), watched);
            }
        }
        let fault = match owner.wait(ctx, self.runtime.ready()) {
            Some(Ok(())) => return Ok(()),
            Some(Err(fault)) => fault,
            None => Fault::ours(
                "the container image did not ask for an event in time. It needs a client of the Lambda Runtime API",
            ),
        };
        std::thread::sleep(GRACE);
        Err(fault)
    }

    /// Starts the container of the agent and returns its ports for the endpoint of the
    /// simulator, the Runtime API and the services by their names.
    fn connect(
        &self,
        owner: &Containers,
        ctx: &Ctx,
        image: &str,
    ) -> Result<(Arc<Agent>, Vec<u16>), Fault> {
        let function = &self.function;
        let (front, forwarding) = owner.endpoint().map_err(Fault::ours)?;
        let sites = names::sites(&function.region, &function.about.account);
        let (authority, tls) = names::certify(&sites).map_err(Fault::ours)?;
        let hosts = sites.keys().map(String::as_str);
        let nowhere = owner.nowhere();
        let run = command::agent(&self.name, &owner.network, image, hosts, nowhere, SOURCE);
        let named = Arc::new(Named { sites, forwarding });
        let targets = vec![
            Target::Address(front.address),
            Target::Service(self.runtime.clone(), None),
            Target::Service(named, Some(tls)),
        ];
        let agent = {
            let _runtime = owner.emulator.runtime().enter();
            let run = owner.engine.command(run);
            Arc::new(Agent::start(run, Arc::new(Discard), targets).map_err(Fault::ours)?)
        };
        self.parts().agent = Some(agent.clone());
        let ports = [front.port, owner.ports.0, owner.ports.1];
        let authorities = front.ca.clone() + &authority;
        let open = agent.configure(&ports, &authorities, String::new());
        let Some(Ok(ports)) = owner.wait(ctx, open) else {
            let reason = agent.reason();
            let reason = if reason.is_empty() {
                "it does not answer"
            } else {
                &reason
            };
            let reason = format!("the agent of the container does not start: {reason}");
            return Err(Fault::ours(reason));
        };
        Ok((agent, ports))
    }

    fn create(
        &self,
        owner: &Containers,
        ctx: &Ctx,
        image: &dyn Image,
        line: &[String],
        variables: &std::collections::BTreeMap<String, String>,
    ) -> Result<(), String> {
        const LOST: &str = "cannot pass the variables of the function";
        let content = command::file(variables)?;
        // Only this user can read it.
        let mut file = tempfile::Builder::new()
            .prefix("tenkacloud-function-")
            .tempfile()
            .map_err(|_| LOST)?;
        file.write_all(&content).map_err(|_| LOST)?;
        let place = file.path().to_str().ok_or(LOST)?;
        let create = command::code(&self.name, &self.function, image, line, place);
        owner.command(ctx, create).map(drop)
    }

    fn extensions(&self, owner: &Containers, ctx: &Ctx) -> Result<Vec<String>, String> {
        let place = format!("{}:/opt/extensions", self.code());
        let runtime = owner.emulator.runtime();
        let mut child = {
            let _runtime = runtime.enter();
            let mut copy = owner.engine.command(["cp", &place, "-"]);
            copy.stdout(Stdio::piped()).spawn()
        }
        .map_err(|_| "the container engine does not start")?;
        let stream = child.stdout.take();
        let archive = Limited {
            runtime,
            ctx,
            stream: stream.ok_or("the container engine does not start")?,
        };
        extensions(archive) // The engine ends with `child`.
    }

    /// Runs a process until the environment ends. The result tells when the runtime
    /// knows about its end.
    fn watch(
        &self,
        owner: &Containers,
        run: Vec<String>,
        watched: Watched,
    ) -> watch::Receiver<bool> {
        let (done, ended) = watch::channel(false);
        let runtime = owner.emulator.runtime();
        let child = {
            let _runtime = runtime.enter();
            let mut process = owner.engine.command(run);
            process
                .stdout(Stdio::piped())
                .stderr(Stdio::piped())
                .kill_on_drop(false)
                .spawn()
        };
        let Ok(mut child) = child else {
            self.runtime
                .fail(Fault::ours("the container engine does not start"));
            done.send_replace(true);
            return ended;
        };
        self.parts().processes.push(ended.clone());
        let (log, closing, runs) = (self.log.clone(), self.closing.clone(), self.runtime.clone());
        runtime.spawn(async move {
            let (out, err) = (child.stdout.take(), child.stderr.take());
            let output = async { tokio::join!(follow(out, &log), follow(err, &log)) };
            tokio::pin!(output);
            let status = tokio::select! {
                status = child.wait() => {
                    // A program that the process started can keep its output open.
                    let _ = tokio::time::timeout(LAST, &mut output).await;
                    status
                }
                _ = &mut output => child.wait().await,
            };
            let status = status.ok();
            if !closing.load(Ordering::Acquire) {
                let fault = match watched {
                    Watched::Main => exit_fault(status),
                    Watched::Extension(name, mut main) => {
                        let _ = tokio::time::timeout(LAST, main.wait_for(|ended| *ended)).await;
                        let line = format!("TenkaCloud Simulator: the extension {name} ended\n");
                        log.write(line.as_bytes());
                        Fault::of_request("Extension.Crash", exit_status(status))
                    }
                };
                runs.fail(fault);
            }
            done.send_replace(true);
        });
        ended
    }

    /// Waits until the engine has started the function's container.
    fn runs(&self, owner: &Containers, ctx: &Ctx) -> bool {
        while !ctx.ended() && !self.runtime.failed() {
            let question = ["inspect", "--format", "{{.State.Running}}", &self.code()];
            let state = owner.command(ctx, question.map(str::to_owned).into());
            if state.is_ok_and(|state| state.trim() == "true") {
                return true;
            }
            let _ = ctx.pause(Duration::from_millis(50));
        }
        false
    }

    /// Removes both containers.
    pub fn close(&self, owner: &Containers) {
        self.closing.store(true, Ordering::Release);
        let ctx = Ctx::lasting(tenka_sim_workload::engine::WAIT);
        let parts = std::mem::take(&mut *self.parts());
        if let Some(agent) = parts.agent {
            let remove = ["rm", "--force", "--volumes", &self.code(), &self.name];
            let _ = owner.command(&ctx, remove.map(str::to_owned).into());
            agent.close();
            owner.wait(&ctx, async {
                for mut process in parts.processes {
                    let _ = process.wait_for(|ended| *ended).await;
                }
                agent.wait().await;
            });
        }
        self.runtime.close();
        drop(parts.loan);
    }
}

/// The emulator that runs an extension of another architecture, if the agent's image
/// has one. Without it, the emulator of the engine runs the extension, as it runs the
/// image. That one may be too old for an extension that is compiled for the processors
/// of Lambda.
fn interpreter(owner: &Containers, ctx: &Ctx, agent: &Agent, architecture: &str) -> Option<String> {
    let tool = match architecture {
        "amd64" => "qemu-x86_64",
        "arm64" => "qemu-aarch64",
        _ => return None,
    };
    if architecture == owner.architecture {
        return None;
    }
    let tool = format!("{}{tool}", owner.tools);
    let variables = [("TOOL".to_owned(), tool)].into_iter().collect();
    let copy = agent.run(
        "/bin/sh",
        command::FIND_INTERPRETER,
        Some(&variables),
        false,
    );
    let copied = owner.wait(ctx, copy)?.is_ok_and(|(code, _)| code == 0);
    copied.then(|| command::INTERPRETER.into())
}
