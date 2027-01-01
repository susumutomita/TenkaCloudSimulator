//! The part of a declaration that the local engine runs. It accepts exactly
//! the declarations whose every member has a local effect, so an execution
//! never ignores part of its definition.
mod build;
mod references;
mod triggers;
pub use build::variables;
pub use references::resolve;

use super::json::{list, object, set, text};
use serde_json::Value;
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_aws_catalog::raw::Fault;
use tenka_sim_rules::aws::codepipeline::{object_key, refs::Watched};

pub const CONNECTION_SOURCE: &str = "Source/CodeStarSourceConnection";
pub const CLONE_FORMAT: &str = "CODEBUILD_CLONE_REF";
const APPROVAL_MINUTES: i64 = 7 * 24 * 60;

#[derive(Clone, Debug, Default)]
pub struct Action {
    pub name: String,
    pub category: String,
    pub provider: String,
    pub namespace: String,
    pub run_order: i64,
    /// Minutes until an approval expires.
    pub timeout: i64,
    pub config: BTreeMap<String, String>,
    pub inputs: Vec<String>,
    pub outputs: Vec<String>,
}
impl Action {
    pub fn kind(&self) -> String {
        format!("{}/{}", self.category, self.provider)
    }
    pub fn option(&self, name: &str) -> &str {
        self.config.get(name).map_or("", String::as_str)
    }
}

#[derive(Debug)]
pub struct Stage {
    pub name: String,
    /// The mode of an automatic retry, or nothing.
    pub retry: String,
    /// By run order, then as they were declared.
    pub actions: Vec<Action>,
}

#[derive(Debug)]
pub struct Plan {
    pub name: String,
    pub role: String,
    pub bucket: String,
    pub queued: bool,
    pub stages: Vec<Stage>,
    /// What starts the pipeline, by source action.
    pub watched: BTreeMap<String, Watched>,
    /// The key of each source with a connection.
    pub sources: BTreeMap<String, String>,
}

type Checked<T = ()> = Result<T, String>;

fn names(value: &Value, member: &str) -> Vec<String> {
    list(value, member)
        .iter()
        .map(|one| text(one, "name").to_owned())
        .collect()
}

impl Plan {
    pub fn of(declaration: &Value, region: &str) -> Result<Self, Fault> {
        read(declaration, region).map_err(|reason| {
            Fault::invalid(format!("The simulator cannot run this pipeline: {reason}"))
        })
    }

    pub fn mode(&self) -> &'static str {
        if self.queued { "QUEUED" } else { "SUPERSEDED" }
    }
}

fn read(declaration: &Value, region: &str) -> Checked<Plan> {
    let queued = match text(declaration, "executionMode") {
        "SUPERSEDED" => false,
        "QUEUED" => true,
        _ => {
            return Err("only the SUPERSEDED and QUEUED execution modes are simulated.".into());
        }
    };
    let store = &declaration["artifactStore"];
    if !store.is_object() {
        return Err("artifactStores for cross-Region actions are not simulated.".into());
    }
    if set(store, "encryptionKey") {
        return Err("artifact encryption with a KMS key is not simulated.".into());
    }
    if set(declaration, "variables") {
        return Err("pipeline variables are not simulated.".into());
    }
    let mut stages = Vec::new();
    let mut known = Known::default();
    for declared in list(declaration, "stages") {
        let mut stage = Stage {
            name: text(declared, "name").into(),
            retry: retry(declared)?,
            actions: list(declared, "actions")
                .iter()
                .map(|one| action(one, region))
                .collect::<Checked<_>>()?,
        };
        stage.actions.sort_by_key(|action| action.run_order);
        known.add(&stage.actions)?;
        stages.push(stage);
    }
    let mut plan = Plan {
        name: text(declaration, "name").into(),
        role: text(declaration, "roleArn").into(),
        bucket: text(store, "location").into(),
        queued,
        stages,
        watched: BTreeMap::new(),
        sources: BTreeMap::new(),
    };
    triggers::read(&mut plan, declaration)?;
    Ok(plan)
}

/// The retry mode of a stage, after the refusal of every other condition.
fn retry(stage: &Value) -> Checked<String> {
    let name = text(stage, "name");
    for key in ["blockers", "onSuccess", "beforeEntry"] {
        if set(stage, key) {
            return Err(format!(
                "stage {name} declares {key}, which is not simulated."
            ));
        }
    }
    let failure = &stage["onFailure"];
    if !set(stage, "onFailure") {
        return Ok(String::new());
    }
    let mode = text(&failure["retryConfiguration"], "retryMode");
    if failure["result"] != "RETRY" || mode.is_empty() || set(failure, "conditions") {
        return Err(format!(
            "onFailure of stage {name} needs the result RETRY with a retryMode and without conditions; nothing else is simulated."
        ));
    }
    Ok(mode.into())
}

fn action(declared: &Value, region: &str) -> Checked<Action> {
    let kind = &declared["actionTypeId"];
    let action = Action {
        name: text(declared, "name").into(),
        category: text(kind, "category").into(),
        provider: text(kind, "provider").into(),
        namespace: text(declared, "namespace").into(),
        run_order: declared["runOrder"].as_i64().unwrap_or(1),
        timeout: declared["timeoutInMinutes"]
            .as_i64()
            .unwrap_or(APPROVAL_MINUTES),
        config: object(&declared["configuration"])
            .map(|(key, value)| (key.clone(), value.as_str().unwrap_or_default().into()))
            .collect(),
        inputs: names(declared, "inputArtifacts"),
        outputs: names(declared, "outputArtifacts"),
    };
    let name = &action.name;
    for key in [
        "roleArn",
        "commands",
        "outputVariables",
        "environmentVariables",
    ] {
        if set(declared, key) {
            return Err(format!(
                "action {name} declares {key}, which is not simulated."
            ));
        }
    }
    if !matches!(text(declared, "region"), other if other.is_empty() || other == region) {
        return Err(format!("action {name} runs in another Region."));
    }
    if list(declared, "outputArtifacts")
        .iter()
        .any(|artifact| set(artifact, "files"))
    {
        return Err(format!("action {name} declares output artifact files."));
    }
    let (inputs, outputs) = backend(&action, text(kind, "version"), declared)?;
    if (action.inputs.len(), action.outputs.len()) != (inputs, outputs) {
        return Err(format!(
            "action {name} needs {inputs} input and {outputs} output artifacts."
        ));
    }
    Ok(action)
}

/// Refuse an action that no local backend runs as declared. The answer is the
/// number of its input and output artifacts.
fn backend(action: &Action, version: &str, declared: &Value) -> Checked<(usize, usize)> {
    let Action { name, .. } = action;
    let kind = action.kind();
    let local = [
        "Source/S3",
        CONNECTION_SOURCE,
        "Build/CodeBuild",
        "Test/CodeBuild",
        "Deploy/S3",
        "Approval/Manual",
    ];
    if version != "1" || !local.contains(&kind.as_str()) {
        return Err(format!(
            "action {name} uses {kind} version {version}; only the Amazon S3 and connection sources, AWS CodeBuild, Amazon S3 deploy and manual approval actions of version 1 have a local backend."
        ));
    }
    if declared["timeoutInMinutes"].is_i64() && kind != "Approval/Manual" {
        return Err(format!(
            "timeoutInMinutes of action {name} applies to manual approvals only."
        ));
    }
    let option = |key| action.option(key);
    let (artifacts, known): (_, &[&str]) = match kind.as_str() {
        "Source/S3" => {
            s3_source(action)?;
            let known = &[
                "S3Bucket",
                "S3ObjectKey",
                "PollForSourceChanges",
                "AllowOverrideForS3ObjectKey",
            ];
            ((0, 1), known)
        }
        CONNECTION_SOURCE => {
            triggers::source(action).map_err(|reason| format!("in action {name}, {reason}."))?;
            let known = &[
                "ConnectionArn",
                "FullRepositoryId",
                "BranchName",
                "OutputArtifactFormat",
                "DetectChanges",
            ];
            ((0, 1), known)
        }
        "Deploy/S3" => {
            if option("BucketName").is_empty()
                || option("Extract") != "false"
                || option("ObjectKey").is_empty()
            {
                return Err(format!(
                    "deploy action {name} needs BucketName, Extract false and ObjectKey; extraction is not simulated."
                ));
            }
            if !object_key(option("ObjectKey")) {
                return Err(format!(
                    "ObjectKey of action {name} is not printable UTF-8 of at most 1024 bytes."
                ));
            }
            ((1, 0), &["BucketName", "Extract", "ObjectKey"])
        }
        "Approval/Manual" => ((0, 0), &["CustomData", "ExternalEntityLink"]),
        _ => {
            build::check(action).map_err(|reason| format!("in action {name}, {reason}."))?;
            ((1, action.outputs.len().min(1)), build::OPTIONS)
        }
    };
    if let Some(unknown) = action
        .config
        .keys()
        .find(|key| !known.contains(&key.as_str()))
    {
        return Err(format!(
            "action {name} sets {unknown}, which is not simulated."
        ));
    }
    Ok(artifacts)
}

fn s3_source(action: &Action) -> Checked {
    let name = &action.name;
    let option = |key| action.option(key);
    if option("S3Bucket").is_empty()
        || option("S3ObjectKey").is_empty()
        || !matches!(option("AllowOverrideForS3ObjectKey"), "" | "true" | "false")
    {
        return Err(format!(
            "source action {name} needs S3Bucket and S3ObjectKey, and AllowOverrideForS3ObjectKey is true or false."
        ));
    }
    if !object_key(option("S3ObjectKey")) {
        return Err(format!(
            "S3ObjectKey of action {name} is not printable UTF-8 of at most 1024 bytes."
        ));
    }
    if option("PollForSourceChanges") != "false" {
        return Err(format!(
            "source action {name} must set PollForSourceChanges to false, because the simulator never polls for source changes."
        ));
    }
    Ok(())
}

/// The artifacts and the namespaces of the actions that end earlier.
#[derive(Default)]
struct Known {
    artifacts: BTreeSet<String>,
    namespaces: BTreeSet<String>,
}
impl Known {
    fn add(&mut self, actions: &[Action]) -> Checked {
        // Outputs and variables reach only a later run order or stage.
        for together in actions.chunk_by(|a, b| a.run_order == b.run_order) {
            for action in together {
                references::check(action, &self.namespaces)?;
                for name in &action.inputs {
                    if !self.artifacts.contains(name) {
                        return Err(format!(
                            "input artifact {name} of action {} is not the output of an earlier action.",
                            action.name
                        ));
                    }
                }
            }
            for action in together.iter().rev() {
                let space = &action.namespace;
                if matches!(space.as_str(), "codepipeline" | "variables")
                    || (!space.is_empty() && !self.namespaces.insert(space.clone()))
                {
                    return Err(format!(
                        "the namespace {space} of action {} is reserved or declared twice.",
                        action.name
                    ));
                }
                for name in &action.outputs {
                    if !self.artifacts.insert(name.clone()) {
                        return Err(format!("output artifact {name} is declared twice."));
                    }
                }
            }
        }
        Ok(())
    }
}
