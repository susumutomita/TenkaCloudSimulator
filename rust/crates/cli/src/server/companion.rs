//! A start in which the operator leaves AWS to the emulator and asks Tenka to fill in
//! what its stacks lack. The operator names only that, so the simulator chooses
//! everything else. An option of the operator always wins.
mod engine;
mod memory;
#[cfg(all(test, unix))]
mod tests;

use anyhow::Result;
use engine::Engine;
pub use engine::Environment;
use std::{
    io::Write,
    path::{Component, Path, PathBuf},
};
use tenka_simulator::hybrid::{
    routes::{Assignments, Plan},
    support::Support,
};
use tenkacloud_simulator::{Options, startup::SIGNING_NAMES};

/// How an engine runs the containers of one part.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Containers {
    /// The absolute path of a Docker-compatible command. Empty runs nothing.
    pub engine: String,
    /// The directory with the engine's own settings, if its commands do not find it
    /// by themselves.
    pub settings: Option<PathBuf>,
    pub network: String,
    pub privileged: bool,
    /// The images are built while the simulator already serves.
    pub later: bool,
}

/// What the operator chose, and then what the simulator chose.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Choice {
    /// The directory for layers and settings. Empty keeps none.
    pub support: String,
    /// The hosts that functions reach.
    pub hosts: Vec<String>,
    pub builds: Containers,
    pub functions: Containers,
}

impl Choice {
    fn of(opts: &Options) -> Self {
        let text = |name: &str| opts.get(name).unwrap_or_default().to_owned();
        Self {
            support: text("aws-support-dir"),
            hosts: opts.values("aws-lambda-host").to_vec(),
            builds: Containers {
                engine: text("build-engine"),
                network: text("build-network"),
                privileged: opts.get("build-privileged") == Some("true"),
                ..Containers::default()
            },
            functions: Containers {
                engine: text("aws-lambda-engine"),
                network: text("aws-lambda-network"),
                ..Containers::default()
            },
        }
    }
}

/// The start that a choice is for.
#[derive(Clone, Debug, Default)]
struct Companion {
    emulator: PathBuf,
    /// An engine can run builds, and functions with an image.
    buildable: bool,
    runnable: bool,
    /// The operator has a CodeBuild worker.
    worker: bool,
    /// The operator has decided about privileged builds.
    privilege: bool,
}

/// The parts of this program that take an engine from here. Until one does, no line
/// may promise its containers.
const BUILDS: bool = false;
const FUNCTIONS: bool = false;

impl Companion {
    fn of(opts: &Options, routes: &Assignments) -> Self {
        Self {
            emulator: clean(opts.get("aws-emulator-dir").unwrap_or_default()),
            buildable: BUILDS && routes.roles && routes.owned("codebuild"),
            runnable: FUNCTIONS && routes.roles && routes.delegated("ecr"),
            worker: opts.get("codebuild-worker-fd").is_some_and(|fd| fd != "0"),
            privilege: opts.supplied("build-privileged"),
        }
    }

    /// Chooses what needs no engine.
    fn places(&self, choice: &mut Choice) -> Vec<String> {
        let mut told = vec!["Tenka completes the AWS Emulator with its default policy, because cloudformation.resources=tenka accompanies *=aws-emulator.".to_owned()];
        if choice.support.is_empty() {
            choice.support = format!("{}.tenkacloud", self.emulator.display());
            told.push(format!(
                "Layers and settings are kept in {}.",
                choice.support
            ));
        }
        if choice.hosts.is_empty() {
            choice.hosts = vec!["*=direct".into()];
            told.push("Lambda functions, and a browser with the published rules, reach public hosts over HTTPS, except those of AWS and of a local Entra.".into());
        }
        told
    }

    fn wants_engine(&self, choice: &Choice) -> bool {
        let open = choice.builds.engine.is_empty() && choice.functions.engine.is_empty();
        open && !self.worker && (self.buildable || self.runnable)
    }

    /// Gives an engine to everything that can use it.
    fn employ(&self, choice: &mut Choice, engine: &Engine) -> Vec<String> {
        let name = engine.command.display();
        let take = |one: &mut Containers| {
            one.engine = name.to_string();
            one.settings = engine.settings.clone();
            one.later = true;
            if one.network.is_empty() {
                one.network = "bridge".into();
            }
        };
        let mut told = Vec::new();
        if self.buildable {
            let builds = &mut choice.builds;
            take(builds);
            builds.privileged |= !self.privilege;
            told.push(format!(
                "CodeBuild builds run in containers of {name}, in its network {}.",
                builds.network
            ));
            if builds.privileged {
                told.push("A project in privileged mode gets a privileged container, which controls this engine.".into());
            }
        }
        if self.runnable {
            take(&mut choice.functions);
            told.push(format!("Lambda functions with a container image run in containers of {name}, in its network {}.", choice.functions.network));
        }
        told.push("Tenka does not limit what a container reaches through its network: that can be your local network and AWS.".into());
        told
    }

    /// Each choice that has an effect outside of the two programs is told to the
    /// operator at once, because the engine can take its time.
    async fn choose(
        &self,
        choice: &mut Choice,
        environment: &Environment,
        tell: &mut dyn FnMut(&str) -> Result<()>,
    ) -> Result<()> {
        for line in self.places(choice) {
            tell(&line)?;
        }
        if !self.wants_engine(choice) {
            return Ok(());
        }
        let (engine, settings) = match environment.engine() {
            Ok(found) => found,
            Err(reason) => return tell(&without_engine(&reason)),
        };
        if let Some(settings) = settings {
            tell(&format!(
                "The container engine uses the settings in {}, because HOME is another directory.",
                settings.display()
            ))?;
        }
        if let Err(reason) = engine.answers().await {
            return tell(&without_engine(&reason));
        }
        if let Some(line) = memory::give(&self.emulator, &engine).await {
            tell(&line)?;
        }
        for line in self.employ(choice, &engine) {
            tell(&line)?;
        }
        Ok(())
    }
}

fn without_engine(reason: &str) -> String {
    format!(
        "Without a container engine, no CodeBuild build and no function with a container image can run: {reason}"
    )
}

/// The shortest text of the same path, without a look at the disk.
fn clean(path: &str) -> PathBuf {
    let mut short = PathBuf::new();
    for part in Path::new(path).components() {
        match (part, short.components().next_back()) {
            (Component::CurDir, _)
            | (Component::ParentDir, Some(Component::RootDir | Component::Prefix(_))) => {}
            (Component::ParentDir, Some(Component::Normal(_))) => {
                short.pop();
            }
            _ => short.push(part),
        }
    }
    if short.as_os_str().is_empty() {
        short.push(".");
    }
    short
}

/// The choices of a start and the directory that they name.
pub struct Chosen {
    pub choice: Choice,
    pub support: Option<Support>,
}

pub fn tell(line: &str) -> Result<()> {
    Ok(writeln!(std::io::stdout().lock(), "{line}")?)
}

/// Chooses what the operator left open, before anything else of the start.
pub async fn open(opts: &Options, plan: Option<&Plan>) -> Result<Chosen> {
    let mut choice = Choice::of(opts);
    let completed = plan.filter(|plan| plan.completed);
    if let Some(plan) = completed {
        let routes = Assignments::of(&plan.routes, SIGNING_NAMES).map_err(anyhow::Error::msg)?;
        Companion::of(opts, &routes)
            .choose(&mut choice, &Environment::current(), &mut tell)
            .await?;
    }
    // The options were checked: this directory requires the one of the emulator.
    let support = Some(&choice.support).filter(|path| !path.is_empty());
    let mut support = support
        .map(|path| Support::open(Path::new(path)))
        .transpose()?;
    if let (Some(support), Some(_)) = (&mut support, completed) {
        support.accompany()?;
        tell("The local account has a Shield Advanced subscription, for stacks that require one.")?;
    }
    Ok(Chosen { choice, support })
}
