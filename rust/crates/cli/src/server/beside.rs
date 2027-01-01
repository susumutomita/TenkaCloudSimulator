//! The use beside the official AWS Emulator, whose private directory the operator
//! names.
use anyhow::{Error, Result};
use hyper::StatusCode;
use std::{net::SocketAddr, path::Path, sync::Arc};
use tenka_simulator::{
    NativeHost, Simulator,
    hybrid::{
        failure::plain,
        forward::Forwarding,
        functions::{self, egress::Egress},
        ports::Ports,
        roles::{RoleCalls, RolePolicies},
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

pub struct Beside {
    pub start: Start,
    pub forwarding: Arc<Forwarding>,
    egress: Option<Arc<Egress>>,
    stop: watch::Sender<bool>,
}

impl Beside {
    /// Call this on the runtime of the program.
    pub fn open(opts: &Options, plan: &Plan) -> Result<Self> {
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
        let hosts = functions::select(
            &start,
            opts.values("aws-lambda-host"),
            opts.get("aws-lambda-host-ca").unwrap_or_default(),
        )?;
        let egress = Egress::open(&start, hosts, calls.clone(), None);
        let ports = Ports {
            calls: Some(calls),
            ..Ports::default()
        };
        let forwarding = Arc::new(start.forwarding(ports));
        Ok(Self {
            start,
            forwarding,
            egress,
            stop,
        })
    }

    /// Serves what the parts ask of this simulator.
    pub fn connect(&self, sim: &Arc<Simulator<NativeHost>>, address: SocketAddr, token: &str) {
        let sim = Arc::downgrade(sim);
        let handler = move |request| match sim.upgrade() {
            Some(sim) => sim.handle(request),
            None => plain(StatusCode::SERVICE_UNAVAILABLE, "The simulator has ended."),
        };
        self.start.own.connect(address.to_string(), token, handler);
    }

    /// Ends every wait and every listener of the parts.
    pub async fn close(&self) {
        self.stop.send_replace(true);
        if let Some(egress) = self.egress.clone() {
            let _ = tokio::task::spawn_blocking(move || egress.close()).await;
        }
    }
}
