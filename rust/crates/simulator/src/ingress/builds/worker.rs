//! Run the build that a request started in the isolated worker. No request
//! holds the database meanwhile.
use super::channel::Channel;
use crate::Simulator;
use http::Request;
use std::{collections::BTreeSet, os::unix::net::UnixStream, sync::Arc};
use tenka_sim_aws::sdk::Verified;
use tenka_sim_aws_catalog::{
    authorize::{Policy, internal},
    value::Failure,
};
use tenka_sim_catalog_compute::codebuild::ports::{Exit, Job, Ran};
use tenka_sim_core::Host;

/// The sockets that the operator connected to isolated workers.
pub struct Worker {
    main: Channel,
    /// Runs the builds that a build starts.
    child: Option<Channel>,
    /// The operations that a build may call, such as `ssm:GetParameter`.
    pub(super) actions: BTreeSet<String>,
}

impl Worker {
    pub fn new(main: UnixStream, child: Option<UnixStream>, actions: BTreeSet<String>) -> Self {
        Self {
            main: Channel::new(main),
            child: child.map(Channel::new),
            actions,
        }
    }
}

/// A request of a running build. Its role may use one operation on every
/// project but its own.
#[derive(Clone)]
pub(crate) struct Child {
    pub role: String,
    pub parent: String,
    pub action: String,
    pub policy: Arc<tenka_sim_core::policy::Policy>,
}

impl Policy for Child {
    fn decide(&mut self, who: &str, action: &str, resource: &str) -> Result<String, Failure> {
        if who != self.role || action != self.action || resource == self.parent {
            return Ok("implicitDeny".into());
        }
        Ok(self.policy.evaluate(action, resource).as_str().into())
    }
    fn snapshot_actions(&mut self, _: &str, _: &[(&str, &str)]) -> Result<Vec<String>, Failure> {
        Err(internal())
    }
}

impl<H: Host> Simulator<H> {
    pub(crate) fn run_build(&self, request: &Request<Vec<u8>>, job: Job) -> Ran {
        let exit = self.exit(request, &job).unwrap_or(Exit::Lost);
        let Job { id, end, .. } = job;
        Ran { id, end, exit }
    }

    /// How the worker ended, or none when there is none for this request. Only
    /// a request that the operator signed for CodeBuild can run a project.
    fn exit(&self, request: &Request<Vec<u8>>, job: &Job) -> Option<Exit> {
        let worker = self.catalog.build_worker.as_ref()?;
        let proof = request.extensions().get::<Verified>()?;
        proof.operator(&["codebuild"])?;
        let child = request.extensions().get::<Child>().is_some();
        let channel = if child {
            worker.child.as_ref()?
        } else {
            &worker.main
        };
        let call = |frame: &_| self.call(proof, child, job, frame);
        let calls = !worker.actions.is_empty();
        Some(channel.run(&self.host, job, calls.then_some(&call)))
    }
}
