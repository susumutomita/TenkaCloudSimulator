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
        ports::Ports,
        roles::{RoleCalls, RolePolicies, StandIns},
        routes::{Assignments, Plan},
        start::Start,
    },
};
use tenkacloud_simulator::{Options, startup::SIGNING_NAMES};
use tokio::{runtime::Handle, sync::watch};

/// The owners of the AWS services, if the operator gave any to the emulator.
pub fn plan(opts: &Options) -> Result<Option<Plan>> {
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
    stop: watch::Sender<bool>,
    /// They evaluate the conditions of roles if the operator chose Tenka for that.
    /// Otherwise they only remove what an earlier start left. The emulator without
    /// CloudFormation has none.
    stand_ins: Option<StandIns>,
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
        let stacks = start.routes.delegated("cloudformation");
        let stand_ins = stacks.then(|| StandIns::open(&start)).transpose()?;
        let conditions = stand_ins.clone().filter(|_| start.routes.conditions);
        let ports = Ports {
            calls: Some(RoleCalls::open(&start, policies)),
            conditions: conditions.map(|own| Arc::new(own) as _),
            ..Ports::default()
        };
        let forwarding = Arc::new(start.forwarding(ports));
        Ok(Self {
            start,
            forwarding,
            stop,
            stand_ins,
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
        if let Some(stand_ins) = &self.stand_ins {
            stand_ins.resume();
        }
    }

    /// Ends every wait and every listener of the parts.
    pub fn close(&self) {
        self.stop.send_replace(true);
    }

    /// Waits for the work that `close` ends. It needs the runtime of the program.
    pub async fn closed(&self) -> Result<()> {
        if let Some(stand_ins) = self.stand_ins.clone() {
            tokio::task::spawn_blocking(move || stand_ins.close()).await?;
        }
        Ok(())
    }
}
