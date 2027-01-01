//! The use beside the official AWS Emulator, whose private directory the operator
//! names.
use anyhow::{Error, Result, ensure};
use hyper::StatusCode;
use std::{net::SocketAddr, path::Path, sync::Arc};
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
        start::Start,
    },
};
use tenkacloud_simulator::{Options, startup::SIGNING_NAMES};
use tokio::{runtime::Handle, sync::watch};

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
}

impl Beside {
    /// Call this on the runtime of the program.
    pub async fn open(opts: &Options, plan: &Plan) -> Result<Self> {
        let (stop, stopped) = watch::channel(false);
        let directory = Path::new(opts.get("aws-emulator-dir").unwrap_or_default());
        let certify = Arc::new(|_: &[String]| Err(Error::msg("no certificate yet")));
        let start = Start::open(
            plan,
            SIGNING_NAMES,
            directory,
            Handle::current(),
            certify,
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
            start,
            forwarding,
            egress,
            images,
            stop,
            stand_ins,
        })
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

    /// Waits for the work that `close` ends. It needs the runtime of the program.
    pub async fn closed(&self) -> Result<()> {
        if let Some(stand_ins) = self.stand_ins.clone() {
            tokio::task::spawn_blocking(move || stand_ins.close()).await?;
        }
        Ok(())
    }
}
