//! The use beside the official AWS Emulator, whose private directory the operator
//! names.
use anyhow::{Error, Result};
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
    NativeHost, Simulator,
    hybrid::{
        browser::{self, Browser, entra::Directory},
        failure::plain,
        forward::Forwarding,
        ports::Ports,
        routes::{Assignments, Plan},
        signin::{self, Link, SignIn},
        start::Start,
        zones::HostedZones,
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

/// The local Entra that the operator names. A completed start finds the ones in the
/// private directory that also holds the SDK profile. Others can write to a directory
/// that is not private.
fn entra(opts: &Options, plan: &Plan) -> Option<Directory> {
    let text = |name: &str| opts.get(name).filter(|text| !text.is_empty());
    if let Some(named) = text("entra-directory") {
        return Some(Directory::named(Path::new(named)));
    }
    let parent = Path::new(text("aws-sdk-dir").filter(|_| plan.completed)?).parent()?;
    let private = parent.is_absolute() && browser::files::is_private(parent);
    private.then(|| Directory::neighbours(parent))
}

pub struct Beside {
    pub start: Start,
    pub forwarding: Arc<Forwarding>,
    browser: Arc<Browser>,
    restoring: Mutex<Option<JoinHandle<()>>>,
    stop: watch::Sender<bool>,
}

/// Tells the operator what an administrator has to do in AWS.
fn linked(link: Link) {
    let _ = writeln!(std::io::stdout().lock(), "{link}");
}

impl Beside {
    /// Call this on the runtime of the program.
    /// `tls` is the certificate of the listeners that the parts open.
    pub fn open(opts: &Options, plan: &Plan, tls: Option<SslAcceptor>) -> Result<Self> {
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
        // Until every pool is as its owner wants it, requests to the user pools wait.
        let restoring = start
            .routes
            .delegated("cognito-idp")
            .then(|| signin::restore_pools(&start))
            .transpose()?;
        let directory = entra(opts, plan);
        let authorities = opts.values("aws-saml-metadata-ca").iter();
        let sign_in = SignIn::new(
            &start,
            signin::Options {
                linked: plan.completed.then(|| Arc::new(linked) as _),
                authorities: authorities.map(Into::into).collect(),
                entra: directory.clone(),
            },
        );
        let hosts = opts.values("aws-lambda-host");
        let browser = Browser::new(
            &start,
            browser::Options {
                outside: plan.completed
                    && (hosts.is_empty() || hosts.iter().any(|host| host == "*=direct")),
                entra: directory,
                sign_in: sign_in.clone().map(|own| own as _),
                ..browser::Options::default()
            },
        );
        let stated = opts.values("hosted-zone");
        let zones = (!stated.is_empty())
            .then(|| HostedZones::new(start.emulator.clone(), stated).map(Arc::new))
            .transpose()?;
        let forwarding = Arc::new(start.forwarding(Ports {
            names: Some(browser.clone()),
            zones: zones.map(|zones| zones as _),
            sign_ins: sign_in.map(|own| own as _),
            ..Ports::default()
        }));
        Ok(Self {
            start,
            forwarding,
            browser,
            restoring: Mutex::new(restoring),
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

    /// Opens the listeners that belong to the directory of the SDK profile.
    pub fn serve(&self, directory: &Path, authority: &str) -> Result<()> {
        self.browser.serve(directory, authority)
    }

    /// Ends every wait and every listener of the parts. It waits for their threads, so
    /// call it where a thread may block.
    pub fn close(&self) {
        self.stop.send_replace(true);
        self.browser.close();
        let restoring = self.restoring.lock();
        if let Some(thread) = restoring.unwrap_or_else(PoisonError::into_inner).take() {
            let _ = thread.join();
        }
    }
}
