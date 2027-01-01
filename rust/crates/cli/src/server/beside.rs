//! The use beside the official AWS Emulator, whose private directory the operator
//! names.
use anyhow::{Error, Result};
use hyper::StatusCode;
use std::{net::SocketAddr, path::Path, sync::Arc};
use tenka_simulator::{
    NativeHost, Simulator, StackTags,
    hybrid::{
        Input,
        channel::{self, Channel, Times},
        failure::plain,
        forward::Forwarding,
        ports::{self, Ports, Stacks},
        prepare::{self, Preparation},
        roles::{RoleCalls, RolePolicies},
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
    channel: Option<Arc<Channel>>,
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
        let parts = channel::Parts {
            policies: policies.clone(),
            names: None,
            pipelines: start
                .routes
                .owned("codepipeline")
                .then(|| start.own.clone()),
            rules: None,
        };
        let stacks = start.routes.delegated("cloudformation");
        let channel = stacks.then(|| Channel::new(&start, parts, Times::default()));
        let archives = opts.values("aws-lambda-layer");
        let prepare = |channel: &Arc<Channel>| -> Result<Arc<dyn Stacks>> {
            let parts = prepare::Parts::default();
            Ok(Preparation::open(&start, channel.clone(), parts, archives)?)
        };
        let ports = Ports {
            stacks: channel.as_ref().map(prepare).transpose()?,
            calls: Some(RoleCalls::open(&start, policies)),
            ..Ports::default()
        };
        let forwarding = Arc::new(start.forwarding(ports));
        Ok(Self {
            start,
            forwarding,
            channel,
            stop,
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
    }

    /// Ends every wait and every listener of the parts. It waits for their threads, so
    /// call it where a thread may block.
    pub fn close(&self) {
        self.stop.send_replace(true);
        if let Some(channel) = &self.channel {
            channel.close();
        }
    }
}
