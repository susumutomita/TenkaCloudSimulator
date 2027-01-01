//! The builds that this simulator runs while the emulator owns something that they
//! use: the projects and their roles, the logs, the objects, or the state machines
//! that start them. It copies no project, no role and no policy, and a request of
//! a build never names the operation.
mod documents;
mod logs;
pub mod places;
mod projects;
pub mod roles;
pub mod routes;
mod sources;
pub mod tasks;
mod worker;

use crate::{
    clock::Ctx,
    emulator::{Call, Emulator, read},
    form::Form,
    routes::Assignments,
    start::Start,
};
use http::{Extensions, Method};
use std::{sync::Arc, time::Duration};
use tenka_sim_catalog_compute::codebuild::ports::{Config, LocalSources, Logs, Sources};
use tokio::sync::watch;

/// The most bytes of a project or of a document of IAM.
const LARGEST: usize = 1 << 20;
const JSON: &str = "application/x-amz-json-1.1";

/// What the native services of this simulator decide for the builds.
#[derive(Clone, Copy)]
pub struct Natives {
    /// Whether the operator signed the request for CodeBuild or CodePipeline in this
    /// Region, or a pipeline of the Region works without a request. Nobody else can
    /// make this simulator ask the emulator with the key of the operator.
    pub operator: fn(&Extensions, &str) -> bool,
    /// Whether a trust policy lets a service assume its role without a condition.
    pub trusts: fn(&str, &str) -> bool,
}

/// What the builds read and write in the emulator, as its operator. The policies of
/// the service role were asked before.
pub struct Delegated {
    emulator: Arc<Emulator>,
    routes: Arc<Assignments>,
    natives: Natives,
    stop: watch::Receiver<bool>,
}

impl Delegated {
    pub fn new(start: &Start, natives: Natives) -> Arc<Self> {
        Arc::new(Self {
            emulator: start.emulator.clone(),
            routes: start.routes.clone(),
            natives,
            stop: start.stop.clone(),
        })
    }

    fn ctx(&self, limit: Duration) -> Ctx {
        Ctx::lasting(limit).stopped_by(self.stop.clone())
    }

    /// The ports of CodeBuild for the chosen owners. `local` writes to the logs of this
    /// simulator. Sources and logs need an owner that the project and its role have in
    /// common, and an event never goes to another store than the one that serves Logs.
    pub fn configure(self: &Arc<Self>, mut config: Config, local: Option<Arc<dyn Logs>>) -> Config {
        let routes = &self.routes;
        let projects = routes.divided("codebuild");
        config.projects = projects.then(|| self.clone() as _);
        config.roles = projects.then(|| self.clone() as _);
        let usable = routes.owned("codebuild") && routes.delegated("iam") == projects;
        config.sources = usable.then(|| -> Arc<dyn Sources> {
            if routes.delegated("s3") {
                self.clone()
            } else {
                Arc::new(LocalSources)
            }
        });
        config.logs = match (usable && routes.enabled("logs"), routes.delegated("logs")) {
            (true, true) => Some(Arc::new(logs::Writer(self.clone()))),
            (true, false) => local,
            _ => None,
        };
        config
    }

    /// Whether the emulator has the service roles of the builds.
    pub fn has_roles(&self) -> bool {
        self.routes.divided("codebuild")
    }

    /// Asks the owner of the projects. An answer that is too large is none.
    fn lookup(&self, ctx: &Ctx, call: Call<'_>) -> Option<Vec<u8>> {
        let answer = self.emulator.call(ctx, call);
        let (data, status) = answer.ok()?;
        (status == 200 && data.len() <= LARGEST).then_some(data)
    }

    fn iam(&self, ctx: &Ctx, region: &str, form: &Form) -> Option<Vec<u8>> {
        let call = Call::new(region, "iam", Method::POST, "/")
            .header("content-type", "application/x-www-form-urlencoded")
            .body(form.encode());
        self.lookup(ctx, call)
    }

    /// One operation of an AWS JSON API with its whole target.
    fn json(
        &self,
        ctx: &Ctx,
        region: &str,
        service: &str,
        target: &str,
        body: Vec<u8>,
    ) -> anyhow::Result<(Vec<u8>, u16)> {
        let media = if service == "dynamodb" {
            "application/x-amz-json-1.0"
        } else {
            JSON
        };
        let call = Call::new(region, service, Method::POST, "/")
            .header("content-type", media)
            .header("x-amz-target", target)
            .body(body);
        read(self.emulator.call_as(ctx, self.emulator.operator(), call))
    }
}
