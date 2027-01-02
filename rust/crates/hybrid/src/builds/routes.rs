//! What a build in a container asks about its service role, and the services that it
//! reaches besides this simulator.
use crate::{
    clock::Ctx,
    emulator::Emulator,
    grants::Grants,
    ports::{Naming, Policies, Principal, Undetermined},
    roles::grants::ServiceRequest,
    routes::Assignments,
    stacks::{at, iam_form, is_role, text_at, xml},
    start::Start,
};
use anyhow::{Context, Result, ensure};
use std::{sync::Arc, time::Duration};
use tenka_sim_workload::{
    routes::{Doubt, Later, Registry, Routes, Session, Sites},
    service::Handler,
};
use tokio::sync::watch;

/// The longest time for one question.
const WAIT: Duration = Duration::from_secs(60);
const SITES: [&str; 1] = ["*.cloudfront.net"];
const ENTRIES: [&str; 3] = [
    "*.execute-api.us-east-1.amazonaws.com",
    "*.auth.us-east-1.amazoncognito.com",
    "cognito-idp.us-east-1.amazonaws.com",
];
const LOOPBACK: &str = "127.0.0.1";

/// The services beside the emulator's own endpoint. Each function runs on a thread
/// that may wait.
pub trait Places: Send + Sync {
    /// The container registry of a Region with a repository.
    fn registry(&self, ctx: &Ctx, region: &str) -> Result<Option<Registry>>;
    /// The local Entra directory, for its names in Azure.
    fn entra(&self) -> Option<Arc<dyn Handler>>;
    /// The distributions by their names or addresses, or nothing without an answer.
    fn distributions(&self, ctx: &Ctx) -> Option<Sites>;
    /// The APIs, sign-in domains, documents of the user pools and sign-in services.
    fn entries(&self, ctx: &Ctx) -> Option<Sites>;
}

/// Tells how far the builds are.
pub trait Course: Send + Sync {
    /// `name` is the same for every call about one build, and `done` is true once.
    fn build(&self, name: &str, text: &str, done: bool);
}

pub struct Roads {
    emulator: Arc<Emulator>,
    grants: Arc<Grants>,
    policies: Arc<dyn Policies>,
    places: Option<Arc<dyn Places>>,
    course: Option<Arc<dyn Course>>,
    /// The emulator serves `ecr`.
    registry: bool,
    sites: bool,
    entries: bool,
    stop: watch::Receiver<bool>,
}

/// Why a service cannot use a role. `source` is the ARN of the resource that the
/// service assumes the role for. A policy outside of the evaluated subset admits none.
pub fn trusts(
    emulator: &Emulator,
    ctx: &Ctx,
    role: &str,
    service: &str,
    source: &str,
) -> Result<()> {
    ensure!(is_role(role), "the role ARN is invalid");
    let mut form = iam_form("GetRole");
    form.set("RoleName", role.rsplit('/').next().unwrap_or_default());
    let (data, status) = emulator.query(ctx, "us-east-1", "iam", &form)?;
    let trust = (status == 200)
        .then(|| {
            xml(&data, |root| {
                let found = at(root, "GetRoleResult>Role").pop()?;
                (text_at(found, "Arn") == role).then(|| text_at(found, "AssumeRolePolicyDocument"))
            })
            .ok()?
        })
        .flatten()
        .context("the AWS Emulator does not return its trust policy")?;
    let request = ServiceRequest {
        service,
        action: "sts:AssumeRole",
        resource: "",
        source,
    };
    let trust = super::documents::plain(&trust).unwrap_or_default();
    let place = if source.is_empty() {
        "this account"
    } else {
        source
    };
    ensure!(
        request.grants(&trust),
        "its trust policy does not allow {service} to assume it for {place}"
    );
    Ok(())
}

/// A question about the policies of a role that has no answer.
pub(super) fn doubt(error: &anyhow::Error) -> Doubt {
    Doubt {
        reason: error.to_string(),
        undecided: error.chain().any(|cause| cause.is::<Undetermined>()),
    }
}

impl Roads {
    /// Whether a build can get its service role: this simulator runs the builds, and IAM,
    /// STS and the sessions of roles are in the emulator.
    pub fn usable(routes: &Assignments) -> bool {
        routes.owned("codebuild") && routes.roles
    }

    /// Nothing if a build cannot get its service role.
    pub fn new(
        start: &Start,
        policies: Option<Arc<dyn Policies>>,
        places: Option<Arc<dyn Places>>,
        course: Option<Arc<dyn Course>>,
    ) -> Option<Arc<Self>> {
        let routes = &start.routes;
        let policies = policies.filter(|_| Self::usable(routes))?;
        Some(Arc::new(Self {
            emulator: start.emulator.clone(),
            grants: start.grants.clone(),
            policies,
            registry: routes.delegated("ecr"),
            sites: start.naming() != Naming::None || routes.viewers,
            entries: routes.browser,
            places,
            course,
            stop: start.stop.clone(),
        }))
    }

    /// Runs a question on a thread that may wait.
    fn ask<T: Send + 'static>(
        &self,
        work: impl FnOnce(&Ctx) -> T + Send + 'static,
    ) -> Later<'static, Option<T>> {
        let ctx = Ctx::lasting(WAIT).stopped_by(self.stop.clone());
        let done = self.emulator.runtime().spawn_blocking(move || work(&ctx));
        Box::pin(async move { done.await.ok() })
    }
}

const ENDED: &str = "the simulator has ended";

impl Routes for Roads {
    fn trusts<'a>(
        &'a self,
        role: &'a str,
        service: &'a str,
        source: &'a str,
    ) -> Later<'a, Result<(), String>> {
        let emulator = self.emulator.clone();
        let (role, service, source) = (role.to_owned(), service.to_owned(), source.to_owned());
        let answer = self.ask(move |ctx| {
            trusts(&emulator, ctx, &role, &service, &source).map_err(|error| error.to_string())
        });
        Box::pin(async move { answer.await.unwrap_or_else(|| Err(ENDED.into())) })
    }

    fn assume<'a>(
        &'a self,
        region: &'a str,
        role: &'a str,
        name: &'a str,
        lifetime: Duration,
    ) -> Later<'a, Result<Session, String>> {
        let (emulator, grants) = (self.emulator.clone(), self.grants.clone());
        let (region, role, name) = (region.to_owned(), role.to_owned(), name.to_owned());
        let answer = self.ask(move |ctx| {
            let issued = emulator
                .role_session(ctx, &grants, &region, &role, &name, lifetime)
                .map_err(|error| error.to_string())?;
            if issued.signer.secret.is_empty() {
                return Err("the AWS Emulator returned invalid credentials".into());
            }
            Ok(Session {
                key: issued.signer.key,
                secret: issued.signer.secret,
                token: issued.signer.token,
                expires: issued.until,
            })
        });
        Box::pin(async move { answer.await.unwrap_or_else(|| Err(ENDED.into())) })
    }

    fn refusal<'a>(
        &'a self,
        region: &'a str,
        role: &'a str,
        session: &'a str,
        action: &'a str,
        resource: &'a str,
    ) -> Later<'a, Result<Option<String>, Doubt>> {
        let policies = self.policies.clone();
        let (region, action) = (region.to_owned(), action.to_owned());
        let resources = [resource.to_owned()];
        let principal = Principal {
            arn: role.into(),
            session: session.into(),
            ..Principal::default()
        };
        let answer = self.ask(move |ctx| {
            policies
                .refusal(ctx, &region, &principal, &action, &resources)
                .map_err(|error| doubt(&error))
        });
        Box::pin(async move {
            answer.await.unwrap_or_else(|| {
                Err(Doubt {
                    reason: ENDED.into(),
                    undecided: false,
                })
            })
        })
    }

    fn registry<'a>(&'a self, region: &'a str) -> Later<'a, Result<Option<Registry>, String>> {
        let Some(places) = self.places.clone().filter(|_| self.registry) else {
            return Box::pin(async { Ok(None) });
        };
        let region = region.to_owned();
        let answer = self.ask(move |ctx| {
            places
                .registry(ctx, &region)
                .map_err(|error| error.to_string())
        });
        Box::pin(async move { answer.await.unwrap_or_else(|| Err(ENDED.into())) })
    }

    fn entra(&self) -> Option<Arc<dyn Handler>> {
        self.places.as_ref()?.entra()
    }

    fn zones(&self) -> Vec<String> {
        if self.places.is_none() {
            return Vec::new(); // Nobody would answer for these names.
        }
        let mut zones: Vec<&str> = Vec::new();
        if self.sites {
            zones.extend(SITES);
        }
        if self.entries {
            zones.extend(ENTRIES);
        }
        if !zones.is_empty() {
            zones.push(LOOPBACK);
        }
        zones.into_iter().map(String::from).collect()
    }

    fn distributions(&self) -> Later<'_, Option<Sites>> {
        let Some(places) = self.places.clone().filter(|_| self.sites) else {
            return Box::pin(async { None });
        };
        let answer = self.ask(move |ctx| places.distributions(ctx));
        Box::pin(async move { answer.await? })
    }

    fn entries(&self) -> Later<'_, Option<Sites>> {
        let Some(places) = self.places.clone().filter(|_| self.entries) else {
            return Box::pin(async { None });
        };
        let answer = self.ask(move |ctx| places.entries(ctx));
        Box::pin(async move { answer.await? })
    }

    fn progress(&self, name: &str, text: &str, done: bool) {
        if let Some(course) = &self.course {
            course.build(name, text, done);
        }
    }
}
