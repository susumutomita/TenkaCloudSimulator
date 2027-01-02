//! The calls of a running build to AWS services. The operator selects the
//! operations at the start, and the role of the build must allow each of them.
use super::{
    channel::{Answer, Frame},
    worker::Child,
};
use crate::{
    Simulator,
    policy::{Identities, Snapshot},
};
use http::StatusCode;
use std::sync::Arc;
use tenka_sim_aws::{
    sdk::Verified,
    worker::{Call, Operation},
};
use tenka_sim_catalog_compute::codebuild::{self, ports::Job};
use tenka_sim_core::Host;
use tenka_sim_rules::aws::ACCOUNT;

/// The most bytes of an answer.
const LONGEST: usize = 48 << 10;

fn denied(operation: &str) -> Answer {
    let message = format!("Local {operation} operation denied.");
    let body = format!(r#"{{"__type":"AccessDeniedException","message":"{message}"}}"#);
    (403, body.into_bytes())
}

/// The running build that calls, and the policy of its role at this moment.
struct Who {
    role: String,
    project: String,
    policy: Snapshot,
}

impl<H: Host> Simulator<H> {
    pub(super) fn call(&self, proof: &Verified, child: bool, job: &Job, frame: &Frame) -> Answer {
        self.answer(proof, child, job, frame)
            .unwrap_or_else(|| denied("build"))
    }

    fn who(&self, job: &Job, region: &str) -> Option<Who> {
        let db = self._state.lock().ok()?;
        let tx = db.unchecked_transaction().ok()?;
        let now = self.host.unix_millis();
        let build = codebuild::active(&tx, &job.region, &job.id, now).ok()??;
        (build.region == region).then_some(())?;
        let service = "codebuild.amazonaws.com";
        let role = tenka_sim_aws::roles::trusted_by(&tx, &build.role, service).ok()??;
        let policy = Identities::snapshot_in(&tx, &role).ok()?;
        policy.policy().is_some().then_some(Who {
            role,
            project: build.project,
            policy,
        })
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
        if operation.direct() {
            let mut db = self._state.lock().ok()?;
            let answer = call.answer(&mut db, &self.host, self.ssm_key.as_ref(), &who.role)?;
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
