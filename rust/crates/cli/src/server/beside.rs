//! The use beside the official AWS Emulator, whose private directory the operator
//! names.
use anyhow::{Error, Result, ensure};
use hyper::StatusCode;
use openssl::ssl::SslAcceptor;
use std::{
    io::Write,
    net::SocketAddr,
    path::Path,
    sync::{Arc, Mutex, PoisonError},
    thread::JoinHandle,
};
use tenka_simulator::{
    NativeHost, Simulator, StackTags,
    hybrid::{
        Input, Reply,
        clock::Ctx,
        failure::plain,
        forward::Forwarding,
        functions::{
            self,
            containers::Containers,
            egress::Egress,
            engine,
            hosts::{NoAnswer, Way},
        },
        ports::{Conditions, Ports},
        registry::Registries,
        roles::{RoleCalls, RolePolicies, StandIns},
        routes::{Assignments, Plan},
        signin::{self, Link, SignIn},
        start::Start,
        support::KeptSettings,
    },
    pipeline_events::Events,
};
use tenkacloud_simulator::{Options, startup::SIGNING_NAMES};
use tokio::{
    runtime::{Handle, Runtime},
    sync::watch,
};

/// The owners of the AWS services, if the operator gave any to the emulator.
pub fn plan(opts: &Options) -> Result<Option<Plan>> {
    let plan = owners(opts)?;
    if plan.is_none() {
        // Nobody prepares functions then.
        let authority = opts.get("aws-lambda-host-ca").unwrap_or_default();
        functions::hosts::admissible(opts.values("aws-lambda-host"), !authority.is_empty(), false)
            .map_err(Error::msg)?;
        engine::admissible(&runners(opts, false), false)?;
    }
    Ok(plan)
}

fn owners(opts: &Options) -> Result<Option<Plan>> {
    let routes = opts.values("aws-route");
    let directory = opts.get("aws-emulator-dir").unwrap_or_default();
    if routes.is_empty() && directory.is_empty() {
        return Ok(None);
    }
    let sdk = opts.get("aws-sdk-dir").is_some_and(|dir| !dir.is_empty());
    let browser = sdk && opts.get("state") == Some(":memory:");
    let plan = Plan::of(routes, browser, SIGNING_NAMES).map_err(Error::msg)?;
    let leaves = Assignments::of(&plan.routes, SIGNING_NAMES).map_err(Error::msg)?;
    Ok(leaves.leaves().then_some(plan))
}

/// What is meant for a local Entra must not reach the real one.
const ENTRA: [&str; 2] = ["graph.microsoft.com", "login.microsoftonline.com"];

/// Stands where functions reach the local Entra, until its part of this simulator does.
struct NoEntra;

impl Way for NoEntra {
    fn send(&self, _: &Ctx, _: Input) -> Result<Reply, NoAnswer> {
        Err(NoAnswer::Unreachable(
            "the local Entra is not connected".into(),
        ))
    }
}

/// The operator's choice to run functions with a container image. Such a container has no
/// way to the local Entra.
fn runners(opts: &Options, entra: bool) -> engine::Options {
    let text = |name| opts.get(name).unwrap_or_default().to_owned();
    let nowhere = ENTRA.iter().filter(|_| entra).map(|host| host.to_string());
    engine::Options {
        engine: text("aws-lambda-engine"),
        agent: text("aws-lambda-agent-image"),
        network: text("aws-lambda-network"),
        nowhere: nowhere.collect(),
        ..engine::Options::default()
    }
}

pub struct Beside {
    pub start: Start,
    pub forwarding: Arc<Forwarding>,
    egress: Option<Arc<Egress>>,
    images: Option<Arc<Containers>>,
    stop: watch::Sender<bool>,
    /// They evaluate the conditions of roles if the operator chose Tenka for that.
    /// Otherwise they only remove what an earlier start left. The emulator without
    /// CloudFormation has none.
    stand_ins: Option<StandIns>,
    _threads: Threads,
}

/// The threads that talk with the emulator. A request can wait for an answer of the
/// emulator while it holds the database, and a thread of the other runtime can wait for
/// the database. If that one had to receive the answer, both would wait for ever.
struct Threads(Option<Runtime>);

impl Threads {
    fn start() -> Result<(Self, Handle)> {
        let mut builder = tokio::runtime::Builder::new_multi_thread();
        let builder = builder.worker_threads(2).thread_name("beside-emulator");
        let runtime = builder.enable_all().build()?;
        let handle = runtime.handle().clone();
        Ok((Self(Some(runtime)), handle))
    }
}

impl Drop for Threads {
    /// The end of a start that failed happens inside of the other runtime, which may not
    /// wait for this one.
    fn drop(&mut self) {
        if let Some(runtime) = self.0.take() {
            runtime.shutdown_background();
        }
    }
}

/// Tells the operator what an administrator has to do in AWS.
fn linked(link: Link) {
    let _ = writeln!(std::io::stdout().lock(), "{link}");
}

impl Beside {
    /// Call this on the runtime of the program.
    pub async fn open(opts: &Options, plan: &Plan) -> Result<Self> {
        let (stop, stopped) = watch::channel(false);
        let directory = Path::new(opts.get("aws-emulator-dir").unwrap_or_default());
        let start = Start::open(
            plan,
            SIGNING_NAMES,
            directory,
            Handle::current(),
            tls,
            stopped,
        )?;
        let policies = Arc::new(RolePolicies(start.emulator.clone()));
        let calls = RoleCalls::open(&start, policies);
        let mut hosts = functions::select(
            &start,
            opts.values("aws-lambda-host"),
            opts.get("aws-lambda-host-ca").unwrap_or_default(),
        )?;
        let registries = Registries::new(start.emulator.clone())?;
        let entra = start.completed || opts.get("entra-directory").is_some_and(|d| !d.is_empty());
        if entra {
            functions::lead(&mut hosts, &ENTRA, &(Arc::new(NoEntra) as _));
        }
        let images = engine::select(&start, runners(opts, entra), registries).await?;
        ensure!(
            images.is_none() || opts.get("aws-sdk-dir").is_some_and(|dir| !dir.is_empty()),
            "--aws-lambda-engine requires --aws-sdk-dir"
        );
        let stacks = start.routes.delegated("cloudformation");
        let stand_ins = stacks.then(|| StandIns::open(&start)).transpose()?;
        let conditions = stand_ins.clone().filter(|_| start.routes.conditions);
        let conditions = conditions.map(|own| Arc::new(own) as Arc<dyn Conditions>);
        let egress = Egress::open(
            &start,
            hosts,
            calls.clone(),
            conditions.clone(),
            images.clone(),
        );
        let ports = Ports {
            calls: Some(calls),
            conditions,
            ..Ports::default()
        };
        let forwarding = Arc::new(start.forwarding(ports));
        Ok(Self {
            forwarding,
            egress,
            images,
            stop,
            stand_ins,
            _threads: threads,
        })
    }

    /// What builds and pipelines use in the emulator, and what the console lists of it.
    pub fn delegation(&self) -> Delegation {
        Delegation {
            builds: Delegated::new(&self.start, natives()),
            stock: Stock::new(&self.start, self.policies.clone()),
            resources: Resources::new(&self.start, None),
        }
    }

    /// Who gets the events of the pipelines of this simulator.
    pub fn events<H: Host>(
        &self,
        sim: &Simulator<H>,
    ) -> Result<Option<Box<dyn Events>>, &'static str> {
        if !Telegraph::wanted(&self.start) {
            return Ok(None);
        }
        let rules = sim.notification_rules()?;
        let notices = Box::new(move |pipeline: &str| rules.of_pipeline(pipeline));
        Ok(Some(Box::new(Telegraph::new(&self.start, notices))))
    }

    /// Serves what the parts ask of this simulator.
    pub fn connect(&self, sim: &Arc<Simulator<NativeHost>>, address: SocketAddr, token: &str) {
        let sim = Arc::downgrade(sim);
        let handler = move |mut request: Input| match sim.upgrade() {
            Some(sim) => {
                if let Some(ports::StackTags(tags)) = request.extensions_mut().remove() {
                    request.extensions_mut().insert(StackTags(tags));
                }
                sim.handle(request)
            }
            None => plain(StatusCode::SERVICE_UNAVAILABLE, "The simulator has ended."),
        };
        self.start.own.connect(address.to_string(), token, handler);
        if let Some(stand_ins) = &self.stand_ins {
            stand_ins.resume();
        }
    }

    /// Gives the containers of functions the HTTPS endpoint of the SDK profile.
    pub fn attach(&self, opts: &Options, address: SocketAddr) -> Result<()> {
        let Some(images) = &self.images else {
            return Ok(());
        };
        let authority = super::containers::authority(opts)?;
        images.attach(&address.to_string(), &authority, self.forwarding.clone())
    }

    /// Ends every wait and every listener of the parts.
    pub async fn close(&self) {
        // The functions hear first that the simulator stops.
        if let Some(images) = self.images.clone() {
            let _ = tokio::task::spawn_blocking(move || images.close()).await;
        }
        self.stop.send_replace(true);
        if let Some(egress) = self.egress.clone() {
            let _ = tokio::task::spawn_blocking(move || egress.close()).await;
        }
    }

    /// Waits for the work of the parts beside the requests, which `close` ends. It needs
    /// the runtime of the program.
    pub async fn closed(&self) -> Result<()> {
        if let Some(stand_ins) = self.stand_ins.clone() {
            tokio::task::spawn_blocking(move || stand_ins.close()).await?;
        }
        if let Some(tasks) = &self.tasks {
            tasks.close().await;
        }
        if let Some(reports) = &self.reports {
            reports.close().await;
        }
        Ok(())
    }
}
