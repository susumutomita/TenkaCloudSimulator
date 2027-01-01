//! What the pipelines of this simulator use in the emulator: the role and the
//! objects of their actions, and who is told of their events.
mod events;
mod objects;

pub use events::{Notices, Telegraph};

use crate::{
    builds::routes::trusts,
    clock::Ctx,
    emulator::Emulator,
    ports::{Policies, Principal},
    start::Start,
};
use std::{sync::Arc, time::Duration};
use tenka_sim_aws_catalog::attach::Allows;
use tokio::sync::watch;

/// The longest time for one step of an action, which holds a transaction.
const WAIT: Duration = Duration::from_secs(60);

/// The roles and the objects of pipelines that the emulator has. An object is written
/// when its action runs, so it stays if the state of the execution cannot be stored.
pub struct Stock {
    emulator: Arc<Emulator>,
    policies: Arc<dyn Policies>,
    /// Which of the two the emulator has.
    pub roles: bool,
    pub objects: bool,
    stop: watch::Receiver<bool>,
}

impl Stock {
    pub fn new(start: &Start, policies: Arc<dyn Policies>) -> Arc<Self> {
        Arc::new(Self {
            emulator: start.emulator.clone(),
            policies,
            roles: start.routes.delegated("iam"),
            objects: start.routes.delegated("s3"),
            stop: start.stop.clone(),
        })
    }

    fn ctx(&self) -> Ctx {
        Ctx::lasting(WAIT).stopped_by(self.stop.clone())
    }

    /// Lets the emulator decide what the role of a pipeline may do. None if the role
    /// does not exist or does not trust CodePipeline for this pipeline.
    pub fn role(self: &Arc<Self>, pipeline: &str, role: &str) -> Option<Allows> {
        let service = "codepipeline.amazonaws.com";
        trusts(&self.emulator, &self.ctx(), role, service, pipeline).ok()?;
        let home = pipeline.split(':').nth(3).unwrap_or_default().to_owned();
        let principal = Principal {
            arn: role.into(),
            session: role.rsplit('/').next().unwrap_or_default().into(),
            ..Principal::default()
        };
        let stock = self.clone();
        Some(Box::new(move |action, resource| {
            let region = region_of(resource).unwrap_or(&home);
            let resources = [resource.to_owned()];
            let answer =
                stock
                    .policies
                    .refusal(&stock.ctx(), region, &principal, action, &resources);
            matches!(answer, Ok(None))
        }))
    }
}

/// The Region in an ARN, which that of an object does not have.
fn region_of(resource: &str) -> Option<&str> {
    let parts = resource.splitn(5, ':').collect::<Vec<_>>();
    (parts.len() == 5 && !parts[3].is_empty()).then(|| parts[3])
}

#[test]
fn an_object_has_the_region_of_its_pipeline() {
    let build = "arn:aws:codebuild:eu-west-1:000000000000:project/app";
    assert_eq!(region_of(build), Some("eu-west-1"));
    assert_eq!(region_of("arn:aws:s3:::artifacts/app/*"), None);
}
