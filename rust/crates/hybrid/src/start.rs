//! One start of the simulator beside the AWS Emulator: what its parts share, and
//! how they come together.
use crate::{
    emulator::Emulator,
    forward::Forwarding,
    grants::Grants,
    ports::{Own, Ports},
    routes::{Assignments, Plan},
    serve::Certify,
};
use anyhow::{Error, Result};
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
    pub certify: Certify,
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
        certify: Certify,
        stop: watch::Receiver<bool>,
    ) -> Result<Self> {
        let routes = Assignments::of(&plan.routes, signing_names).map_err(Error::msg)?;
        let grants = Arc::<Grants>::default();
        if routes.conditions || !plan.types.is_empty() {
            grants.keep_secrets();
        }
        Ok(Self {
            emulator: Arc::new(Emulator::open(directory, runtime)?),
            grants,
            routes: Arc::new(routes),
            types: plan.types.clone().into(),
            completed: plan.completed,
            own: Own::default(),
            certify,
            stop,
        })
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
