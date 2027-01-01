//! What the operator gave the builds of AWS CodeBuild at the start: sources in
//! the local S3, logs in the local CloudWatch Logs and the isolated worker.
#[cfg(unix)]
mod calls;
#[cfg(unix)]
mod channel;
#[cfg(unix)]
pub use worker::Worker;
#[cfg(unix)]
pub(crate) mod worker;

use crate::{NativeHost, Simulator};
use http::Extensions;
use rusqlite::Transaction;
use std::{collections::BTreeSet, sync::Arc};
use tenka_sim_aws::logs::build::{self as log, Event};
use tenka_sim_aws_catalog::{authorize::internal, value::Failure};
use tenka_sim_catalog_compute::codebuild::ports::{
    Caller, Config, Emit, Handoff, LocalSources, LogEvent, Logs,
};
use tenka_sim_core::Host;

/// The options of the isolated worker.
#[derive(Default)]
pub struct Options {
    /// The operations that a build may call, such as `ssm:GetParameter`.
    pub actions: BTreeSet<String>,
    /// The variables of a request that the history of a build keeps.
    pub history: BTreeSet<String>,
    #[cfg(unix)]
    pub worker: Option<Worker>,
}

#[derive(Default)]
pub(crate) struct Builds {
    config: Option<Arc<Config>>,
    #[cfg(unix)]
    worker: Option<Worker>,
    #[cfg(unix)]
    actions: BTreeSet<String>,
}

impl Builds {
    /// Give a request what its build may use, and a place for the build that
    /// has to run before the answer.
    pub(crate) fn attach(&self, extensions: &mut Extensions) -> Handoff {
        let handoff = Handoff::default();
        if let Some(config) = &self.config {
            extensions.insert(config.clone());
            extensions.insert(handoff.clone());
        }
        handoff
    }
}

impl<H: Host> Simulator<H> {
    /// Use the local stores for builds when the operator routed the services
    /// of both sides to this simulator.
    pub fn with_builds(mut self, options: Options) -> Self {
        let routes = self.access.as_ref().map(|access| &access.authority.3);
        let enabled = |name: &str| routes.is_some_and(|routes| routes.enabled(name));
        if !enabled("codebuild") {
            return self;
        }
        let mut config = Config {
            sources: Some(Arc::new(LocalSources)),
            history: options.history,
            ..Config::default()
        };
        if enabled("logs") {
            config.logs = Some(Arc::new(LocalLogs(Arc::default())));
        }
        #[cfg(unix)]
        {
            config.worker = options.worker.is_some();
            self.catalog.builds.worker = options.worker;
            self.catalog.builds.actions = options.actions;
        }
        self.catalog.builds.config = Some(Arc::new(config));
        self
    }
}

/// The CloudWatch Logs of this process, written as the role of the build.
struct LocalLogs(Arc<NativeHost>);

impl Logs for LocalLogs {
    fn prepare(
        &self,
        caller: Caller<'_>,
        tx: &Transaction<'_>,
        event: LogEvent<'_>,
    ) -> Result<Option<Emit>, Failure> {
        let Some(allows) = caller.policy(tx, event.role)? else {
            return Ok(None);
        };
        let first = event.status == "IN_PROGRESS";
        let event = Event {
            region: caller.region.into(),
            group: event.group.into(),
            stream: event.stream.into(),
            status: event.status.into(),
        };
        let host = self.0.clone();
        if !log::prepare(tx, &*host, &*allows, &event, first).map_err(|_| internal())? {
            return Ok(None);
        }
        Ok(Some(Box::new(move |db| {
            // A deleted log or a full store changes nothing about the build.
            if log::write(db, &*host, &event).is_err() {
                host.log("The log of a CodeBuild build could not be written.");
            }
        })))
    }
}
