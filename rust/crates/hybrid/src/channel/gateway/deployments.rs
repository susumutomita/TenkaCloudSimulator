//! The deployments that make changed responses visible in the stages of a REST API. A
//! deployment is a snapshot of the methods. CloudFormation makes its own before the
//! methods change, so Tenka copies it after the change.
use super::{
    change::{Change, Target, apply},
    responses::CHANGES,
};
use crate::{
    channel::{
        Channel,
        asks::{MISSING, StackAction, about},
        read::{list, text},
        request::CustomRequest,
    },
    clock::Ctx,
    failure::unanswered,
    form::Form,
    provision::{GatewayResponses, METHOD_RESPONSES_TYPE, StageDeployment},
};
use anyhow::{Result, bail};
use http::Method;
use regex::Regex;
use serde_json::{Value, json};
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::LazyLock,
};

static COPY: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(&format!(
        r" \({METHOD_RESPONSES_TYPE} for ([A-Za-z0-9_-]+(?::[A-Za-z0-9_-]+)?)\)$"
    ))
    .expect("the pattern is valid")
});

fn is_deployment(id: &str) -> bool {
    let known = |b: u8| b.is_ascii_alphanumeric() || b == b'_' || b == b'-';
    (1..=128).contains(&id.len()) && id.bytes().all(known)
}

/// The emulator can keep the physical ID of a deployment that the caller removed and
/// brought back. Only the same generation can use its copy again.
fn snapshot(id: &str, generation: &str) -> String {
    if generation == "legacy" {
        return id.into();
    }
    format!("{id}:{generation}")
}

/// What a request states about the deployments.
pub struct Step {
    pub stated: GatewayResponses,
    pub previous: BTreeMap<String, String>,
    pub undone: bool,
    /// The helper ends.
    pub ends: bool,
}

/// What the API has.
#[derive(Debug, Default)]
struct Inventory {
    /// The description of each deployment.
    described: BTreeMap<String, String>,
    /// The copies of Tenka, by snapshot.
    made: BTreeMap<String, String>,
    /// The deployment of each stage.
    serving: BTreeMap<String, String>,
    /// The deployments of canaries.
    canaries: BTreeSet<String>,
}

/// What is left to do.
#[derive(Debug, Default, PartialEq, Eq)]
struct Work {
    actions: Vec<StackAction>,
    /// The deployments to copy, with the name of the snapshot.
    create: Vec<(String, String)>,
    /// The copies that nobody needs any more.
    remove: Vec<String>,
}

impl Step {
    fn snapshots(&self) -> BTreeMap<&str, String> {
        let all = self.stated.snapshots.iter().filter(|_| !self.ends);
        all.map(|(id, generation)| (id.as_str(), snapshot(id, generation)))
            .collect()
    }

    /// The deployment that a stage gets. It is empty for a copy that does not exist yet.
    fn target(&self, stage: &StageDeployment, made: &BTreeMap<String, String>) -> String {
        if self.ends {
            return stage.first.clone();
        }
        let id = match stage.deployment.as_str() {
            "" => &stage.first,
            _ => &stage.deployment,
        };
        match self.stated.snapshots.get(id) {
            Some(generation) => made.get(&snapshot(id, generation)).cloned(),
            None => Some(id.clone()),
        }
        .unwrap_or_default()
    }

    /// Plans the switches, the new copies and the cleanup. It is an error if a stage is
    /// missing.
    fn plan(&self, arn: &str, has: &Inventory) -> Result<Work> {
        let mut work = Work::default();
        for stage in &self.stated.stages {
            let Some(present) = has.serving.get(&stage.stage_name) else {
                if self.undone {
                    continue;
                }
                return Err(about(CHANGES, "StageName", MISSING));
            };
            let wanted = self.target(stage, &has.made);
            if wanted.is_empty() || *present != wanted {
                let place = format!("{arn}/stages/{}", stage.stage_name);
                work.actions
                    .push(StackAction::new("apigateway:PATCH", place));
            }
        }
        // On the rollback of an update, only copies of the failed request can go. An
        // older deletion that was denied must not come back.
        let mut keep = BTreeMap::new();
        if self.undone && !self.ends {
            keep.extend(has.made.keys().map(|key| (key.clone(), true)));
        }
        for (id, generation) in &self.previous {
            keep.insert(snapshot(id, generation), !self.undone);
        }
        for (id, key) in self.snapshots() {
            if !has.made.contains_key(&key) {
                work.create.push((id.to_owned(), key.clone()));
            }
            keep.insert(key, true);
        }
        if !work.create.is_empty() {
            let place = format!("{arn}/deployments");
            work.actions
                .push(StackAction::new("apigateway:POST", place));
        }
        // What the stages have after the switches decides about the cleanup.
        let mut planned = has.serving.clone();
        for stage in &self.stated.stages {
            if let Some(present) = planned.get_mut(&stage.stage_name) {
                *present = self.target(stage, &has.made);
            }
        }
        let active = |id: &String| has.canaries.contains(id) || planned.values().any(|at| at == id);
        for (key, id) in &has.made {
            if keep.get(key) == Some(&true) || active(id) {
                continue;
            }
            if !self.undone {
                let place = format!("{arn}/deployments/{id}");
                work.actions
                    .push(StackAction::new("apigateway:DELETE", place));
            }
            work.remove.push(id.clone());
        }
        Ok(work)
    }
}

/// The deployments of one API in the emulator.
pub struct Deployments<'a> {
    channel: &'a Channel,
    region: &'a str,
    request: &'a CustomRequest,
    step: Step,
    path: String,
}

impl<'a> Deployments<'a> {
    pub fn new(
        channel: &'a Channel,
        region: &'a str,
        request: &'a CustomRequest,
        step: Step,
    ) -> Self {
        Self {
            channel,
            region,
            request,
            path: format!("/restapis/{}", step.stated.rest_api_id),
            step,
        }
    }

    fn arn(&self) -> String {
        format!("arn:aws:apigateway:{}::{}", self.region, self.path)
    }

    fn call<T>(
        &self,
        ctx: &Ctx,
        (operation, verb, suffix): (&'static str, Method, &str),
        query: Form,
        input: Option<Value>,
        read: impl FnOnce(&Value) -> Option<T>,
    ) -> Result<T> {
        let path = format!("{}{suffix}", self.path);
        let body = input.map(|input| input.to_string().into());
        let (data, status) = self
            .channel
            .emulator
            .rest(ctx, self.region, "apigateway", verb, &path, query, body)
            .map_err(|error| error.context(unanswered(operation, "RestApiId", 0)))?;
        let answer = (status / 100 == 2)
            .then(|| read(&serde_json::from_slice(&data).unwrap_or_default()))
            .flatten();
        match answer {
            Some(answer) => Ok(answer),
            None => bail!(unanswered(operation, "RestApiId", status)),
        }
    }

    fn inventory(&self, ctx: &Ctx) -> Result<Inventory> {
        let mut has = Inventory::default();
        let mut position = String::new();
        loop {
            let mut query = Form::of([("limit", "500")]);
            if !position.is_empty() {
                query.set("position", &position);
            }
            let asks = ("GetDeployments", Method::GET, "/deployments");
            let (rows, next) = self.call(ctx, asks, query, None, |page| {
                page.as_object()?;
                let rows = list(&page["item"], |one| {
                    Some((text(&one["id"])?, text(&one["description"])?))
                });
                Some((rows?, text(&page["position"])?))
            })?;
            for (id, description) in rows {
                let copy = COPY.captures(&description);
                if let Some(key) = copy.and_then(|found| found.get(1)) {
                    has.made.insert(key.as_str().into(), id.clone());
                }
                has.described.insert(id, description);
            }
            if next.is_empty() {
                break;
            }
            position = next;
        }
        let asks = ("GetStages", Method::GET, "/stages");
        let stages = self.call(ctx, asks, Form::default(), None, |answer| {
            answer.as_object()?;
            list(&answer["item"], |one| {
                let canary = text(&one["canarySettings"]["deploymentId"])?;
                Some((
                    text(&one["stageName"])?,
                    text(&one["deploymentId"])?,
                    canary,
                ))
            })
        })?;
        for (name, deployment, canary) in stages {
            has.serving.insert(name, deployment);
            has.canaries.insert(canary);
        }
        Ok(has)
    }

    /// Makes each new deployment once after the writes to the methods. Stages that come
    /// later share the same snapshot, also after more changes of responses.
    pub fn redeploy(&self, ctx: &Ctx, changes: &[Change<Target<'_>>]) -> Result<()> {
        const FIELD: &str = "RestApiId";
        let (channel, region, request) = (self.channel, self.region, self.request);
        let arn = self.arn();
        let reads = ["/deployments", "/stages"]
            .map(|list| StackAction::new("apigateway:GET", format!("{arn}{list}")));
        channel.allow_all(ctx, region, request, FIELD, &reads)?;
        let mut has = self.inventory(ctx)?;
        let work = self.step.plan(&arn, &has)?;
        // Nothing is written before the stack may do all of it.
        channel.allow_all(ctx, region, request, FIELD, &work.actions)?;
        apply(ctx, changes)?;
        let none = Form::default;
        for (id, key) in work.create {
            let original = has.described.get(&id).cloned().unwrap_or_default();
            let input =
                json!({"description": format!("{original} ({METHOD_RESPONSES_TYPE} for {key})")});
            let asks = ("CreateDeployment", Method::POST, "/deployments");
            let made = self.call(ctx, asks, none(), Some(input), |answer| {
                answer.as_object()?;
                text(&answer["id"])
            })?;
            if !is_deployment(&made) {
                return Err(about("CreateDeployment", "DeploymentId", MISSING));
            }
            has.made.insert(key, made);
        }
        for stage in &self.step.stated.stages {
            let wanted = self.step.target(stage, &has.made);
            let Some(present) = has.serving.get_mut(&stage.stage_name) else {
                continue;
            };
            if *present == wanted {
                continue;
            }
            let change = json!({"op": "replace", "path": "/deploymentId", "value": wanted});
            let input = json!({"patchOperations": [change]});
            let suffix = format!("/stages/{}", stage.stage_name);
            let asks = ("UpdateStage", Method::PATCH, suffix.as_str());
            self.call(ctx, asks, none(), Some(input), |_| Some(()))?;
            *present = wanted;
        }
        for id in work.remove {
            if self.step.undone {
                // A denied cleanup must not stop the restoration before it.
                let action =
                    StackAction::new("apigateway:DELETE", format!("{arn}/deployments/{id}"));
                channel.allow(ctx, region, request, FIELD, action)?;
            }
            let suffix = format!("/deployments/{id}");
            let asks = ("DeleteDeployment", Method::DELETE, suffix.as_str());
            self.call(ctx, asks, none(), None, |_| Some(()))?;
        }
        Ok(())
    }
}
