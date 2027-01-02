//! The container engine of this computer, the images in it and the operator's choice
//! to run functions there.
use super::containers::{Containers, Parts};
use crate::{
    clock::Ctx,
    ports::{Image, Images},
    start::Start,
};
use anyhow::{Context, Error, Result, anyhow, bail, ensure};
use std::{
    io,
    path::PathBuf,
    process::Stdio,
    sync::{Arc, MutexGuard, PoisonError},
};
use tenka_sim_workload::{
    engine::{Engine, WAIT, network, tail},
    images::{self, Later, Progress},
};
use tokio::{
    io::{AsyncRead, AsyncReadExt},
    runtime::Handle,
    sync::watch,
    time::Instant,
};

/// The image of the support directory that has node.
const TARGET: &str = "agent";

/// The operator's choice to run functions with a container image in local containers.
/// Without an engine, nobody runs them.
#[derive(Default)]
pub struct Options {
    /// The absolute path of a Docker-compatible command.
    pub engine: String,
    /// The directory with the engine's own settings, if it does not find them.
    pub settings: Option<PathBuf>,
    /// A local image with node. It connects a function's container to the simulator.
    pub agent: String,
    /// Prepares an image if `agent` is empty, and tells the operator about it.
    pub build: Option<Progress>,
    /// The simulator starts before that image is ready.
    pub later: bool,
    /// The container network, none unless the operator names one.
    pub network: String,
    /// The hosts that no container reaches, although its network may have them.
    pub nowhere: Vec<String>,
}

/// An image with node.
pub(super) enum Agent {
    Ready(String),
    Later(Arc<Later>),
}

/// A copy of an image in the engine.
pub(super) struct Copied {
    name: String,
    done: watch::Receiver<Option<Result<(), String>>>,
    pub used: Instant,
}

/// Reads the output of a process as long as the work may last.
pub(super) struct Limited<'a, S> {
    pub runtime: &'a Handle,
    pub ctx: &'a Ctx,
    pub stream: S,
}

impl<S: AsyncRead + Unpin> io::Read for Limited<'_, S> {
    fn read(&mut self, buffer: &mut [u8]) -> io::Result<usize> {
        self.runtime.block_on(async {
            tokio::select! {
                length = self.stream.read(buffer) => length,
                ended = self.ctx.end() => Err(io::Error::other(ended)),
            }
        })
    }
}

/// Checks the operator's choice. Nothing if it names no engine. `usable` tells that
/// somebody prepares the functions of an emulator whose registry and roles are known.
pub fn admissible(options: &Options, usable: bool) -> Result<Option<Engine>> {
    if options.engine.is_empty() {
        ensure!(
            options.agent.is_empty() && options.network.is_empty(),
            "--aws-lambda-agent-image and --aws-lambda-network require --aws-lambda-engine"
        );
        return Ok(None);
    }
    let engine = Engine::new(&options.engine)
        .context("--aws-lambda-engine must be the absolute path of a Docker-compatible command")?
        .with_settings(options.settings.clone());
    ensure!(
        usable,
        "--aws-lambda-engine requires a policy that lets tenka provision AWS::Lambda::Function, and Amazon ECR and role sessions in the same AWS Emulator"
    );
    Ok(Some(engine))
}

/// Finds the engine and the image with node. Nothing if the operator names no engine.
pub async fn select(
    start: &Start,
    options: Options,
    images: Arc<dyn Images>,
) -> Result<Option<Arc<Containers>>> {
    let reads = start.routes.delegated("ecr") && start.routes.roles;
    let usable = reads && start.provisions(super::FUNCTION);
    let Some(engine) = admissible(&options, usable)? else {
        return Ok(None);
    };
    let prepared = match options.build {
        Some(progress) if options.agent.is_empty() => {
            if options.later {
                Some(Agent::Later(Later::start(engine.clone(), TARGET, progress)))
            } else {
                let built = images::build(&engine, TARGET, &progress).await;
                Some(Agent::Ready(built.map_err(Error::msg)?))
            }
        }
        _ => None,
    };
    let agent = match prepared {
        Some(agent) => agent,
        None if options.agent.is_empty() || options.agent.starts_with('-') => bail!(
            "--aws-lambda-engine requires --aws-lambda-agent-image, a local image with node, or --aws-support-dir to build one"
        ),
        None => Agent::Ready(options.agent),
    };
    ensure!(
        options.network.is_empty() || network(&options.network),
        "--aws-lambda-network must name a network of the container engine other than host"
    );
    let agent = match agent {
        Agent::Ready(name) => {
            let id = engine.local_image(&name).await;
            Agent::Ready(id.map_err(Error::msg)?)
        }
        later => later,
    };
    let question = ["version", "--format", "{{.Server.Arch}}"].map(str::to_owned);
    let ctx = Ctx::lasting(WAIT).stopped_by(start.stop.clone());
    let architecture = run(&engine, &ctx, question.into())
        .await
        .map_err(|reason| anyhow!("the container engine is not available: {reason}"))?;
    let none = || "none".to_owned();
    let parts = Parts {
        engine,
        network: Some(options.network)
            .filter(|name| !name.is_empty())
            .unwrap_or_else(none),
        agent,
        architecture: architecture.trim().into(),
        nowhere: options.nowhere,
        images,
    };
    Ok(Some(Containers::new(start, parts)))
}

/// Runs the engine and returns its output or its own error message.
async fn run(engine: &Engine, ctx: &Ctx, arguments: Vec<String>) -> Result<String, String> {
    let mut command = engine.command(arguments);
    command.stdout(Stdio::piped()).stderr(Stdio::piped());
    let output = tokio::select! {
        output = command.output() => output.map_err(|error| error.to_string())?,
        ended = ctx.end() => return Err(ended.to_string()),
    };
    if output.status.success() {
        return Ok(String::from_utf8_lossy(&output.stdout).into_owned());
    }
    let reason = tail(&output.stderr);
    Err(if reason.is_empty() {
        super::fault::exit_status(Some(output.status))
    } else {
        reason
    })
}

impl Containers {
    /// Runs the engine and returns its output or its own error message.
    pub(super) fn command(&self, ctx: &Ctx, arguments: Vec<String>) -> Result<String, String> {
        let runtime = self.emulator.runtime();
        runtime.block_on(run(&self.engine, ctx, arguments))
    }

    /// The ID of the image with node.
    pub(super) fn agent(&self, ctx: &Ctx) -> Result<String, String> {
        match &self.parts.agent {
            Agent::Ready(id) => Ok(id.clone()),
            Agent::Later(later) => match self.wait(ctx, later.wait()) {
                Some(image) => image,
                None => Err("the time for it is over".into()),
            },
        }
    }

    fn copying(&self) -> MutexGuard<'_, ()> {
        self.copying.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Starts to copy an image to the engine, or joins a copy that runs.
    pub(super) fn copy(
        &self,
        image: &Arc<dyn Image>,
    ) -> watch::Receiver<Option<Result<(), String>>> {
        let digest = image.digest().to_owned();
        let mut state = self.state();
        if let Some(copied) = state.copies.get_mut(&digest) {
            copied.used = Instant::now();
            return copied.done.clone();
        }
        let (done, copied) = watch::channel(None);
        let stopped = || Some(Err("the simulator stops".to_owned()));
        let Some(me) = self.me.upgrade().filter(|_| !self.ctx.ended()) else {
            done.send_replace(stopped());
            return copied;
        };
        let (name, image) = (image.name(), image.clone());
        let entry = Copied {
            name: name.clone(),
            done: copied.clone(),
            used: Instant::now(),
        };
        state.copies.insert(digest.clone(), entry);
        drop(state);
        self.crew.start("function-image", move || {
            let _copying = me.copying();
            let question = ["image", "inspect", "--format", "{{.Id}}", &name];
            // One can be there from an earlier process.
            let result = match me.command(&me.ctx, question.map(str::to_owned).into()) {
                Ok(_) => Ok(()),
                Err(_) => image
                    .load(&me.ctx, me.engine.command(["load", "--quiet"]))
                    .map_err(|e| e.to_string()),
            };
            if result.is_err() {
                me.forget(&digest);
            }
            done.send_replace(Some(result));
        });
        copied
    }

    /// Makes the next event copy the image again.
    pub(super) fn forget(&self, digest: &str) {
        self.state().copies.remove(digest);
    }

    /// Deletes a copy. The engine refuses while another simulator uses it.
    pub(super) fn remove(&self, copied: &Copied) {
        let _copying = self.copying();
        let remove = ["image", "rm", &copied.name].map(str::to_owned);
        let _ = self.command(&Ctx::lasting(WAIT), remove.into());
    }
}
