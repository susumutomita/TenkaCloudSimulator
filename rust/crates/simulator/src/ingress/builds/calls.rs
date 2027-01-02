//! The calls of a running build to AWS services. The operator selects the
//! operations at the start, and the role of the build must allow each of them.
use super::{
    channel::{Answer, Frame},
    worker::Child,
};
use crate::{
    Simulator,
    policy::{Identities, Policy},
};
use http::StatusCode;
use std::sync::Arc;
use tenka_sim_aws::{
    sdk::Verified,
    worker::{Call, Operation},
};
use tenka_sim_catalog_compute::codebuild::{self, ports::Job};
use tenka_sim_core::Host;
#[cfg(feature = "official-aws")]
use tenka_sim_hybrid::builds::roles::Role;
use tenka_sim_rules::aws::ACCOUNT;

/// The most bytes of an answer.
const LONGEST: usize = 48 << 10;
#[cfg(feature = "official-aws")]
const ROLE: &str = "arn:aws:iam::000000000000:role/";

fn denied(operation: &str) -> Answer {
    let message = format!("Local {operation} operation denied.");
    let body = format!(r#"{{"__type":"AccessDeniedException","message":"{message}"}}"#);
    (403, body.into_bytes())
}

/// The running build that calls, and the policy of its role at this moment.
struct Who {
    role: String,
    project: String,
    policy: Policy,
    /// The AWS Emulator has the role.
    delegated: bool,
}

impl<H: Host> Simulator<H> {
    pub(super) fn call(&self, proof: &Verified, child: bool, job: &Job, frame: &Frame) -> Answer {
        self.answer(proof, child, job, frame)
            .unwrap_or_else(|| denied("build"))
    }

    /// A build is active during the whole question about its role, but no request waits
    /// for the database while the AWS Emulator answers.
    fn who(&self, job: &Job, region: &str) -> Option<Who> {
        let mut db = self._state.lock().ok()?;
        let tx = db.transaction().ok()?;
        let now = self.host.unix_millis();
        let build = codebuild::active(&tx, &job.region, &job.id, now).ok()??;
        (build.region == region).then_some(())?;
        #[cfg(feature = "official-aws")]
        if let Some(builds) = self.delegated_roles() {
            drop(tx);
            drop(db);
            return Some(Who {
                policy: builds.role(region, &build.role)?.0?,
                role: build.role.strip_prefix(ROLE).unwrap_or(&build.role).into(),
                project: build.project,
                delegated: true,
            });
        }
        let service = "codebuild.amazonaws.com";
        let role = tenka_sim_aws::roles::trusted_by(&tx, &build.role, service).ok()??;
        let policy = Identities::snapshot_in(&tx, &role).ok()?.policy()?.clone();
        Some(Who {
            role,
            project: build.project,
            policy,
            delegated: false,
        })
    }

    /// Single items and objects of the AWS Emulator.
    #[cfg(feature = "official-aws")]
    fn outside(&self, frame: &Frame, who: Who) -> Option<Answer> {
        let builds = &self.catalog.delegation.as_ref()?.builds;
        let role = Role(Some(who.policy));
        let (region, data) = (&frame.region, &frame.payload);
        Some(match frame.target.strip_prefix("DynamoDB_20120810.") {
            Some(action) => builds.item(region, &role, action, data.clone()),
            None => builds.object_of(region, &role, &frame.target, data),
        })
    }
    #[cfg(not(feature = "official-aws"))]
    fn outside(&self, _: &Frame, _: Who) -> Option<Answer> {
        None
    }

    fn answer(&self, proof: &Verified, child: bool, job: &Job, frame: &Frame) -> Option<Answer> {
        let operation = Operation::of(&frame.target)?;
        let action = operation.action;
        let region = proof.operator(&["codebuild", "codepipeline"])?;
        if operation.service() != frame.service
            || region != frame.region
            || !self.catalog.build_worker.as_ref()?.actions.contains(action)
        {
            return None;
        }
        let who = self.who(job, region)?;
        let call = Call {
            target: &frame.target,
            region: &frame.region,
            payload: &frame.payload,
        };
        if operation.external() {
            return self.outside(frame, who);
        }
        if operation.direct() {
            let mut db = self._state.lock().ok()?;
            let policy = who.delegated.then_some(&who.policy);
            let key = self.ssm_key.as_ref();
            let answer = call.answer(&mut db, &self.host, key, &who.role, policy)?;
            return (1..=LONGEST).contains(&answer.1.len()).then_some(answer);
        }
        if child {
            return None;
        }
        if !operation.admits(&frame.payload) {
            return Some(denied("child build"));
        }
        let mut request = call.request()?;
        request.extensions_mut().insert(proof.clone());
        request.extensions_mut().insert(Child {
            role: who.role.clone(),
            parent: format!(
                "arn:aws:codebuild:{region}:{ACCOUNT}:project/{}",
                who.project
            ),
            action: action.into(),
            policy: Arc::new(who.policy),
        });
        let lost = || {
            let body =
                br#"{"__type":"InternalFailure","message":"Child build reply unavailable."}"#;
            (502, body.to_vec())
        };
        let Ok(reply) = self.serve_child(&who.role, &mut request) else {
            return Some(lost());
        };
        let status = reply.status();
        let body = reply.into_body();
        Some(if !(1..=LONGEST).contains(&body.len()) {
            lost()
        } else if status == StatusCode::FORBIDDEN {
            denied("child build")
        } else {
            (status.as_u16(), body)
        })
    }
}
