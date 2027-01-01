//! The use beside the official AWS Emulator, whose private directory the operator
//! names.
use anyhow::{Error, Result, ensure};
use hyper::StatusCode;
use std::{net::SocketAddr, path::Path, sync::Arc};
use tenka_simulator::{
    Host, NativeHost, Simulator, builds,
    containers::Routes,
    delegation::{Delegation, natives},
    hybrid::{
        builds::{Delegated, routes::Roads, tasks::Tasks},
        failure::plain,
        forward::Forwarding,
        pipelines::{Stock, Telegraph},
        ports::{Policies, Ports},
        progress::{Reporter, Reports},
        resources::Resources,
        roles::{RoleCalls, RolePolicies, StandIns},
        routes::{Assignments, Plan},
        start::Start,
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
    /// What a build in a container needs, if this simulator can give it that.
    pub routes: Option<Arc<dyn Routes>>,
    policies: Arc<dyn Policies>,
    /// The builds that state machines of the emulator start.
    tasks: Option<Arc<Tasks>>,
    reports: Option<Arc<Reports>>,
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

impl Beside {
    pub fn open(opts: &Options, plan: &Plan) -> Result<Self> {
        let (threads, runtime) = Threads::start()?;
        let (stop, stopped) = watch::channel(false);
        let directory = Path::new(opts.get("aws-emulator-dir").unwrap_or_default());
        let certify = Arc::new(|_: &[String]| Err(Error::msg("no certificate yet")));
        let start = Start::open(plan, SIGNING_NAMES, directory, runtime, certify, stopped)?;
        for action in opts.values("codebuild-allow-action") {
            let service = action.split_once(':').unwrap_or_default().0;
            let external = builds::external_action(action);
            ensure!(
                start.routes.enabled(service) && start.routes.delegated(service) == external,
                "no compatible route for {action}"
            );
        }
        let policies: Arc<dyn Policies> = Arc::new(RolePolicies(start.emulator.clone()));
        let stacks = start.routes.delegated("cloudformation");
        let stand_ins = stacks.then(|| StandIns::open(&start)).transpose()?;
        let conditions = stand_ins.clone().filter(|_| start.routes.conditions);
        let reports = Reports::open(&start, None);
        let reporter = reports.clone().map(|reports| Arc::new(Reporter(reports)));
        let course = reporter.clone().map(|reporter| reporter as _);
        let routes = Roads::new(&start, Some(policies.clone()), None, course);
        let ports = Ports {
            calls: Some(RoleCalls::open(&start, policies.clone())),
            conditions: conditions.map(|own| Arc::new(own) as _),
            progress: reporter.map(|reporter| reporter as _),
            ..Ports::default()
        };
        let forwarding = Arc::new(start.forwarding(ports));
        Ok(Self {
            forwarding,
            routes: routes.map(|routes| routes as _),
            tasks: Tasks::open(&start, policies.clone()),
            policies,
            reports,
            start,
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
