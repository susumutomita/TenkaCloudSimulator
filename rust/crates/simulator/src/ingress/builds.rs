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
use rusqlite::Transaction;
use std::{collections::BTreeSet, sync::Arc};
use tenka_sim_aws::logs::build::{self as log, Event};
use tenka_sim_aws_catalog::{authorize::internal, value::Failure};
use tenka_sim_catalog_compute::codebuild::ports::{
    Caller, Config, Emit, LocalSources, LogEvent, Logs,
};
use tenka_sim_core::Host;

/// What the operator gave the builds besides the routes.
#[derive(Default)]
pub struct Options {
    /// The variables of a request that the history of a build keeps.
    pub history: BTreeSet<String>,
    #[cfg(unix)]
    pub worker: Option<Worker>,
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
            ..Config::clone(&self.catalog.codebuild)
        };
        if enabled("logs") {
            config.logs = Some(Arc::new(LocalLogs(Arc::default())));
        }
        #[cfg(unix)]
        {
            config.worker = options.worker.is_some();
            self.catalog.build_worker = options.worker;
        }
        self.catalog.codebuild = Arc::new(config);
        self
    }
}

/// The CloudWatch Logs of this process, written as the role of the build.
#[derive(Default)]
pub(super) struct LocalLogs(Arc<NativeHost>);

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
