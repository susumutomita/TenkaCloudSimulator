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
use http::{Request, StatusCode};
use std::sync::Arc;
use tenka_sim_aws::{sdk::Verified, shared::Principal};
use tenka_sim_catalog_compute::codebuild::{self, ports::Job};
use tenka_sim_core::Host;
use tenka_sim_rules::aws::ACCOUNT;

/// The most bytes of an answer.
const LONGEST: usize = 48 << 10;

/// The operations that a build can call. Those of S3 and DynamoDB need the AWS
/// Emulator, so the start refuses them without one.
fn action(target: &str) -> Option<&'static str> {
    Some(match target {
        "AmazonSSM.GetParameter" => "ssm:GetParameter",
        "CodeBuild_20161006.StartBuild" => "codebuild:StartBuild",
        "CodeBuild_20161006.BatchGetBuilds" => "codebuild:BatchGetBuilds",
        _ => return None,
    })
}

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

fn request(frame: &Frame) -> Option<Request<Vec<u8>>> {
    Request::post("http://simulator.invalid/")
        .header("content-type", "application/x-amz-json-1.1")
        .header("x-amz-target", &frame.target)
        .header("x-simulator-region", &frame.region)
        .body(frame.payload.clone())
        .ok()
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
        let action = action(&frame.target)?;
        let (owner, operation) = action.split_once(':')?;
        let region = proof.operator(&["codebuild", "codepipeline"])?;
        if owner != frame.service
            || region != frame.region
            || !self.catalog.build_worker.as_ref()?.actions.contains(action)
        {
            return None;
        }
        let who = self.who(job, region)?;
        if owner == "ssm" {
            let mut db = self._state.lock().ok()?;
            let (key, role) = (self.ssm_key.as_ref(), Principal::Local(&who.role));
            let reply =
                tenka_sim_aws::ssm::handle(&mut db, &self.host, key, role, &request(frame)?);
            let status = reply.status().as_u16();
            let body = reply.into_body();
            return (1..=LONGEST)
                .contains(&body.len())
                .then_some((status, body));
        }
        if child {
            return None;
        }
        // A build selects a project and sets plain variables. It never changes
        // the buildspec, the source, the role or the runtime of a project.
        let members: &[&str] = match operation {
            "StartBuild" => &["projectName", "environmentVariablesOverride"],
            _ => &["ids"],
        };
        if !tenka_sim_aws::shared::members(&frame.payload, members) {
            return Some(denied("child build"));
        }
        let mut request = request(frame)?;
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
