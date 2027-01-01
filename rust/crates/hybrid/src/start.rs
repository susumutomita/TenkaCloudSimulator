//! One start of the simulator beside the AWS Emulator: what its parts share, and
//! how they come together.
use crate::{
    emulator::Emulator,
    forward::Forwarding,
    grants::Grants,
    ports::{Naming, Own, Ports},
    routes::{Assignments, Plan},
};
use anyhow::{Error, Result};
use openssl::ssl::SslAcceptor;
use std::{path::Path, sync::Arc};
use tokio::{runtime::Handle, sync::watch};

/// What every part of a start can use.
#[derive(Clone)]
pub struct Start {
    pub emulator: Arc<Emulator>,
    pub grants: Arc<Grants>,
    pub routes: Arc<Assignments>,
    /// The types that Tenka prepares in the stacks of the emulator.
    pub types: Arc<[&'static str]>,
    /// The operator named no owners for some work and gets that of the bundled
    /// policy.
    pub completed: bool,
    /// The services of this simulator.
    pub own: Own,
    /// The certificate of every listener on 127.0.0.1 besides the one of the
    /// simulator. Its authority is the one in the SDK profile, without which there
    /// is none.
    pub tls: Option<SslAcceptor>,
    /// Turns true at the end.
    pub stop: watch::Receiver<bool>,
}

impl Start {
    /// Reads the private directory of the emulator. Nothing is sent yet.
    pub fn open(
        plan: &Plan,
        signing_names: &'static str,
        directory: &Path,
        runtime: Handle,
        tls: Option<SslAcceptor>,
        stop: watch::Receiver<bool>,
    ) -> Result<Self> {
        let routes = Assignments::of(&plan.routes, signing_names).map_err(Error::msg)?;
        let grants = Arc::<Grants>::default();
        if routes.conditions || !plan.types.is_empty() {
            grants.keep_secrets();
        }
        // The AWS Emulator creates the pipelines of its own CodePipeline. Notification
        // rules are for the pipelines of Tenka only.
        let pipelines = routes.owned("codepipeline");
        let types = plan.types.iter().copied().filter(|kind| {
            pipelines
                || !matches!(
                    *kind,
                    "AWS::CodePipeline::Pipeline" | "AWS::CodeStarNotifications::NotificationRule"
                )
        });
        let types = types.collect();
        Ok(Self {
            emulator: Arc::new(Emulator::open(directory, runtime)?),
            grants,
            routes: Arc::new(routes),
            types,
            completed: plan.completed,
            own: Own::default(),
            tls,
            stop,
        })
    }

    /// Whether Tenka prepares this type in the stacks of the emulator.
    pub fn provisions(&self, kind: &str) -> bool {
        self.types.contains(&kind)
    }

    /// A completed start leaves the distributions of static content at their
    /// loopback addresses, for programs that expect them there.
    pub fn naming(&self) -> Naming {
        if !self.provisions("AWS::CloudFront::Distribution") {
            Naming::None
        } else if self.completed && self.routes.viewers {
            Naming::Dynamic
        } else {
            Naming::All
        }
    }

    pub fn forwarding(&self, ports: Ports) -> Forwarding {
        Forwarding {
            emulator: self.emulator.clone(),
            routes: (*self.routes).clone(),
            grants: self.grants.clone(),
            ports,
            stop: self.stop.clone(),
        }
    }
}
