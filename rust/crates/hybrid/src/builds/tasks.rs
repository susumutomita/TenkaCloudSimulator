//! The state machines of the emulator that start builds of this simulator.
use super::routes::doubt;
use crate::{
    clock::Ctx,
    emulator::Emulator,
    failure::EmulatorFailure,
    form::Form,
    ports::{Builds, Owned, OwnedCall, Policies, Principal},
    start::Start,
    stacks::{text_at, xml},
};
use anyhow::{Context, Error, Result};
use serde_json::Value;
use std::{
    sync::{Arc, OnceLock},
    time::Duration,
};
use tenka_sim_workload::{
    routes::{Doubt, Later},
    tasks::{Bridge, Fault, Machines},
};
use tokio::sync::watch;

const MEDIA: &str = "application/x-amz-json-1.0";
const WAIT: Duration = Duration::from_secs(60);
/// Step Functions holds a question for a task for up to a minute.
const TASK: Duration = Duration::from_secs(90);

/// The emulator and the CodeBuild of this simulator, as the worker needs them.
struct Shop {
    emulator: Arc<Emulator>,
    policies: Arc<dyn Policies>,
    builds: Arc<dyn Owned>,
    stop: watch::Receiver<bool>,
}

/// The ARN that the emulator gives to this simulator.
fn identity(emulator: &Emulator, ctx: &Ctx, region: &str) -> Result<String> {
    let form = Form::of([
        ("Action", "GetCallerIdentity"),
        ("Version", "2011-06-15"),
    ]);
    let answer = emulator.query(ctx, region, "sts", &form).ok();
    answer
        .filter(|(_, status)| *status == 200)
        .and_then(|(data, _)| {
            xml(&data, |root| text_at(root, "GetCallerIdentityResult>Arn")).ok()
        })
        .filter(|arn| arn.starts_with("arn:aws:iam::"))
        .context("cannot read the identity of this simulator in the AWS Emulator")
}

impl Shop {
    fn ctx(&self, limit: Duration) -> Ctx {
        Ctx::lasting(limit).stopped_by(self.stop.clone())
    }

    /// Runs work on a thread that may wait.
    fn apart<T: Send + 'static>(
        &self,
        work: impl FnOnce(&Ctx) -> T + Send + 'static,
    ) -> Later<'static, Option<T>> {
        let ctx = self.ctx(WAIT);
        let done = self.emulator.runtime().spawn_blocking(move || work(&ctx));
        Box::pin(async move { done.await.ok() })
    }
}

impl Machines for Shop {
    fn operator<'a>(&'a self, region: &'a str) -> Later<'a, Result<String, String>> {
        let (emulator, region) = (self.emulator.clone(), region.to_owned());
        let answer = self.apart(move |ctx| {
            identity(&emulator, ctx, &region).map_err(|error| error.to_string())
        });
        Box::pin(async move { answer.await.unwrap_or_else(|| Err(String::new())) })
    }

    fn states<'a>(
        &'a self,
        region: &'a str,
        operation: &'a str,
        input: Value,
    ) -> Later<'a, Result<Value, Fault>> {
        let ctx = self.ctx(TASK);
        let target = format!("AWSStepFunctions.{operation}");
        Box::pin(async move {
            self.emulator
                .json_later(&ctx, region, "states", MEDIA, &target, &input)
                .await
                .map_err(|error| {
                    let failure = EmulatorFailure::of(&error);
                    Fault(failure.map_or_else(String::new, |failure| failure.code.clone()))
                })
        })
    }

    fn refusal<'a>(
        &'a self,
        region: &'a str,
        role: &'a str,
        action: &'a str,
        resource: &'a str,
    ) -> Later<'a, Result<Option<String>, Doubt>> {
        let policies = self.policies.clone();
        let (region, action) = (region.to_owned(), action.to_owned());
        let resources = [resource.to_owned()];
        let principal = Principal {
            arn: role.into(),
            ..Principal::default()
        };
        let answer = self.apart(move |ctx| {
            policies
                .refusal(ctx, &region, &principal, &action, &resources)
                .map_err(|error| doubt(&error))
        });
        Box::pin(async move {
            answer.await.unwrap_or_else(|| {
                Err(Doubt {
                    reason: "the simulator has ended".into(),
                    undecided: false,
                })
            })
        })
    }

    fn codebuild<'a>(
        &'a self,
        region: &'a str,
        _: &'a str,
        operation: &'a str,
        input: Value,
    ) -> Later<'a, (u16, Vec<u8>)> {
        let builds = self.builds.clone();
        let (region, target) = (
            region.to_owned(),
            format!("CodeBuild_20161006.{operation}"),
        );
        let answer = self.apart(move |ctx| {
            let call = OwnedCall {
                region: &region,
                service: "codebuild",
                target: &target,
                session: "",
                body: input.to_string().into_bytes(),
            };
            let reply = builds.serve(ctx, call);
            (reply.status().as_u16(), reply.into_body())
        });
        Box::pin(async move { answer.await.unwrap_or_default() })
    }
}

/// The worker of the activities that stand for these builds.
pub struct Tasks {
    bridge: Bridge,
    emulator: Arc<Emulator>,
    builder: OnceLock<String>,
}

impl Tasks {
    /// Nothing if this simulator runs no builds for the roles of the emulator. The
    /// state machines of earlier stacks are served, too.
    pub fn open(start: &Start, policies: Arc<dyn Policies>) -> Option<Arc<Self>> {
        if !start.routes.owned("codebuild") || start.types.is_empty() {
            return None;
        }
        let shop = Shop {
            emulator: start.emulator.clone(),
            policies,
            builds: Arc::new(start.own.clone()),
            stop: start.stop.clone(),
        };
        let bridge = {
            let _inside = start.emulator.runtime().enter();
            Bridge::new(Arc::new(shop))
        };
        if start.provisions("AWS::StepFunctions::StateMachine") {
            bridge.resume();
        }
        Some(Arc::new(Self {
            bridge,
            emulator: start.emulator.clone(),
            builder: OnceLock::new(),
        }))
    }

    /// Ends every worker. The state machines decide whether they build again.
    pub async fn close(&self) {
        self.bridge.close().await;
    }
}

impl Builds for Tasks {
    fn open(&self, ctx: &Ctx, region: &str) -> Result<String> {
        self.emulator.runtime().block_on(async {
            tokio::select! {
                opened = self.bridge.open(region) => opened.map_err(Error::msg),
                ended = ctx.end() => Err(ended.into()),
            }
        })
    }

    fn identity(&self, ctx: &Ctx, region: &str) -> Result<String> {
        if let Some(known) = self.builder.get() {
            return Ok(known.clone());
        }
        let found = identity(&self.emulator, ctx, region)?;
        Ok(self.builder.get_or_init(|| found).clone())
    }
}
