//! The use beside the official AWS Emulator, whose private directory the operator
//! names. This connects the parts of one start.
mod stated;
mod threads;

use super::companion::Choice;
use anyhow::{Result, ensure};
use hyper::StatusCode;
use openssl::ssl::SslAcceptor;
use stated::{build_actions, entra, runners};
use std::{
    io::Write,
    net::SocketAddr,
    path::Path,
    sync::{Arc, Mutex, Once, PoisonError},
    thread::JoinHandle,
};
use tenka_simulator::{
    Host, NativeHost, Simulator, StackTags,
    containers::{self, Setup},
    delegation::{Delegation, natives},
    hybrid::{
        Input,
        browser::{self, Browser, entra::HOSTS},
        builds::{Delegated, places::Reached, routes::Roads, tasks::Tasks},
        channel::{self, Channel, Times, notification_rule::NotificationRules},
        failure::plain,
        forward::Forwarding,
        functions::{self, containers::Containers, egress::Egress, engine, entra::ToEntra},
        pipelines::{Stock, Telegraph},
        ports::{self, CodeChanges, Conditions, Policies, Ports, PublicLayers, Stacks},
        prepare::{self, Preparation},
        progress::{Reporter, Reports},
        registry::Registries,
        resources::Resources,
        roles::{RoleCalls, RolePolicies, StandIns},
        routes::Plan,
        signin::{self, Link, SignIn},
        start::Start,
        support::{KeptSettings, Support},
        zones::HostedZones,
    },
    pipeline_events::Events,
};
use tenkacloud_simulator::{Options, startup::SIGNING_NAMES};
use threads::Threads;
use tokio::sync::watch;

pub use stated::plan;

pub struct Beside {
    pub start: Start,
    pub forwarding: Arc<Forwarding>,
    /// The builds in containers, if the start has an engine for them.
    pub builds: Option<Arc<Setup>>,
    policies: Arc<dyn Policies>,
    rules: Arc<NotificationRules>,
    parts: Arc<Parts>,
    /// The builds that state machines of the emulator start.
    tasks: Option<Arc<Tasks>>,
    reports: Option<Arc<Reports>>,
    /// They evaluate the conditions of roles if the operator chose Tenka for that.
    /// Otherwise they only remove what an earlier start left. The emulator without
    /// CloudFormation has none.
    stand_ins: Option<StandIns>,
    _threads: Threads,
}

/// The parts with threads and listeners of their own.
struct Parts {
    stop: watch::Sender<bool>,
    browser: Arc<Browser>,
    channel: Option<Arc<Channel>>,
    egress: Option<Arc<Egress>>,
    images: Option<Arc<Containers>>,
    settings: Option<Arc<KeptSettings>>,
    restoring: Mutex<Option<JoinHandle<()>>>,
    ended: Once,
}

impl Parts {
    /// It waits for the threads. Only the first call does something.
    fn close(&self) {
        self.ended.call_once(|| self.end());
    }

    fn end(&self) {
        // The functions hear first that the simulator stops.
        if let Some(images) = &self.images {
            images.close();
        }
        self.stop.send_replace(true);
        if let Some(channel) = &self.channel {
            channel.close();
        }
        if let Some(egress) = &self.egress {
            egress.close();
        }
        self.browser.close();
        let restoring = self.restoring.lock();
        if let Some(thread) = restoring.unwrap_or_else(PoisonError::into_inner).take() {
            let _ = thread.join();
        }
        if let Some(settings) = &self.settings {
            settings.close();
        }
    }
}

/// Parts that have files in the directory of the SDK profile. They end with this, so
/// that the directory is empty when the profile removes it.
pub struct Served(Arc<Parts>);

impl Drop for Served {
    fn drop(&mut self) {
        tokio::task::block_in_place(|| self.0.close());
    }
}

/// Tells the operator what an administrator has to do in AWS.
fn linked(link: Link) {
    let _ = writeln!(std::io::stdout().lock(), "{link}");
}

impl Beside {
    /// `tls` is the certificate of the listeners that the parts open.
    pub async fn open(
        opts: &Options,
        plan: &Plan,
        choice: &Choice,
        support: Option<Support>,
        tls: Option<SslAcceptor>,
    ) -> Result<Self> {
        let (threads, runtime) = Threads::start()?;
        let (stop, stopped) = watch::channel(false);
        let directory = Path::new(opts.get("aws-emulator-dir").unwrap_or_default());
        let start = Start::open(plan, SIGNING_NAMES, directory, runtime, tls, stopped)?;
        build_actions(opts, &start.routes)?;
        let layers = support.as_ref().map(|support| {
            let layers = support.layers(&start);
            Arc::new(layers) as Arc<dyn PublicLayers>
        });
        let stated = opts.values("hosted-zone");
        let zones = (!stated.is_empty())
            .then(|| HostedZones::new(start.emulator.clone(), stated).map(Arc::new))
            .transpose()?;
        let directory = entra(opts, plan);
        let authority = opts.get("aws-lambda-host-ca").unwrap_or_default();
        let mut hosts = functions::select(&start, &choice.hosts, authority)?;
        if let Some(directory) = &directory {
            let way = ToEntra::new(&start, directory.clone());
            functions::lead(&mut hosts, &HOSTS, &(Arc::new(way) as _));
        }
        let registries = Registries::new(start.emulator.clone())?;
        // The builds are checked first, because the functions then prepare an image.
        let usable = Roads::usable(&start.routes);
        let builds = super::containers::check(opts, choice, usable).await?;
        let runners = runners(opts, choice, directory.is_some());
        let images = engine::select(&start, runners, registries.clone()).await?;
        ensure!(
            images.is_none() || opts.get("aws-sdk-dir").is_some_and(|dir| !dir.is_empty()),
            "--aws-lambda-engine requires --aws-sdk-dir"
        );

        // Everything from here on can send requests to the emulator.
        let settings = support.map(|support| support.keep(&start)).transpose()?;
        // Until every pool is as its owner wants it, requests to the user pools wait.
        let restoring = start
            .routes
            .delegated("cognito-idp")
            .then(|| signin::restore_pools(&start))
            .transpose()?;
        let policies: Arc<dyn Policies> = Arc::new(RolePolicies(start.emulator.clone()));
        let calls = RoleCalls::open(&start, policies.clone());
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
        let reports = Reports::open(&start, None);
        let reporter = reports.clone().map(|reports| Arc::new(Reporter(reports)));
        let authorities = opts.values("aws-saml-metadata-ca").iter();
        let sign_in = SignIn::new(
            &start,
            signin::Options {
                linked: plan.completed.then(|| Arc::new(linked) as _),
                authorities: authorities.map(Into::into).collect(),
                entra: directory.clone(),
            },
        );
        let browser = Browser::new(
            &start,
            browser::Options {
                outside: plan.completed && choice.hosts.iter().any(|host| host == "*=direct"),
                entra: directory,
                sign_in: sign_in.clone().map(|own| own as _),
                registries: Some(registries.clone()),
                tell_page: reports.clone().map(|reports| {
                    Arc::new(move |address: &str, command: &str| reports.page(address, command))
                        as _
                }),
            },
        );
        let rules = Arc::<NotificationRules>::default();
        let channel = stacks.then(|| {
            let parts = channel::Parts {
                policies: policies.clone(),
                names: Some(browser.clone()),
                pipelines: start
                    .routes
                    .owned("codepipeline")
                    .then(|| start.own.clone()),
                rules: Some(rules.clone()),
            };
            Channel::new(&start, parts, Times::default())
        });
        let tasks = Tasks::open(&start, policies.clone());
        let prepare = |channel: &Arc<Channel>| -> Result<Arc<dyn Stacks>> {
            let parts = prepare::Parts {
                functions: egress.clone().map(|egress| egress as _),
                code: images.clone().map(|images| images as Arc<dyn CodeChanges>),
                layers,
                builds: tasks.clone().map(|tasks| tasks as _),
                zones: zones.clone().map(|zones| zones as _),
            };
            let archives = opts.values("aws-lambda-layer");
            Ok(Preparation::open(&start, channel.clone(), parts, archives)?)
        };
        let stacks = channel.as_ref().map(prepare).transpose()?;
        let routes = Roads::new(
            &start,
            Some(policies.clone()),
            Some(Arc::new(Reached {
                addresses: browser.clone(),
                registries,
            })),
            reporter.clone().map(|reporter| reporter as _),
        );
        let forwarding = Arc::new(start.forwarding(Ports {
            stacks,
            calls: Some(calls),
            conditions,
            settings: settings.clone().map(|kept| kept as _),
            names: Some(browser.clone()),
            zones: zones.map(|zones| zones as _),
            sign_ins: sign_in.map(|own| own as _),
            progress: reporter.map(|reporter| reporter as _),
        }));
        Ok(Self {
            forwarding,
            builds: builds
                .zip(routes)
                .map(|(checked, routes)| containers::setup(checked, routes)),
            policies,
            rules,
            parts: Arc::new(Parts {
                stop,
                browser,
                channel,
                egress,
                images,
                settings,
                restoring: Mutex::new(restoring),
                ended: Once::new(),
            }),
            tasks,
            reports,
            stand_ins,
            start,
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
        let store = rules.clone();
        self.rules
            .connect(Box::new(move |work| store.with(|db| work(db))));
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

    /// Opens the listeners that belong to the directory of the SDK profile.
    pub fn serve(&self, directory: &Path, authority: &str) -> Result<Served> {
        let served = Served(self.parts.clone());
        self.parts.browser.serve(directory, authority)?;
        Ok(served)
    }

    /// Gives the containers of functions the HTTPS endpoint of the SDK profile.
    pub fn attach(&self, opts: &Options, address: SocketAddr) -> Result<()> {
        let Some(images) = &self.parts.images else {
            return Ok(());
        };
        let authority = super::containers::authority(opts)?;
        images.attach(&address.to_string(), &authority, self.forwarding.clone())
    }

    /// Ends every wait and every listener of the parts.
    pub async fn close(&self) {
        let parts = self.parts.clone();
        let _ = tokio::task::spawn_blocking(move || parts.close()).await;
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

impl Drop for Beside {
    /// A start that fails later ends the parts, too.
    fn drop(&mut self) {
        self.parts.stop.send_replace(true);
    }
}
