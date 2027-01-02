//! Build and test actions run as container builds of AWS CodeBuild. A build
//! reads the input artifact and stores the output artifact itself, both as the
//! service role of its project.
use super::{
    Result,
    action::allowed,
    broken,
    execution::{Execution, detail},
    job::{Acted, Job, artifact, failed},
    json::text,
    plan::{Action, Plan, variables},
    work::{Fetch, Order},
};
use rusqlite::params;
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    raw::{Raw, json_object},
    references::Error,
    store::{self, Row},
    value::Failure,
};
use tenka_sim_catalog_compute::codebuild::{
    self, Build, Scope, Steps,
    admit::{self, Start},
    ports::{Config, Pipeline},
    start,
};

/// The build that an action started.
pub struct Admitted {
    pub id: String,
    /// What the action gives to later ones when the build succeeds.
    pub artifacts: Vec<Value>,
}

/// An action whose build or read of a repository goes on.
struct Open {
    seq: i64,
    execution: i64,
    id: String,
    action: String,
    detail: Value,
}

impl Job<'_, '_> {
    /// Admit the build of an action. It runs once the transaction committed.
    pub fn build(
        &self,
        plan: &Plan,
        execution: &Execution,
        action: &Action,
        source: &Value,
    ) -> Acted<Admitted> {
        if Config::of(self.extensions).containers.is_none() {
            return failed(
                "ConfigurationError",
                "The simulator was started without an engine for container builds.",
            );
        }
        let allows = self.role(plan)?;
        let project = action.option("ProjectName");
        let arn = format!(
            "arn:aws:codebuild:{}:{}:project/{project}",
            self.region, self.account
        );
        for verb in ["codebuild:StartBuild", "codebuild:BatchGetBuilds"] {
            allowed(&allows, plan, verb, &arn)?;
        }
        let revisions = self.revisions(execution.seq)?.artifacts;
        let revision = revisions
            .iter()
            .rfind(|revision| revision["name"] == source["name"]);
        let location = &source["s3location"];
        let mut pipeline = Pipeline {
            name: plan.name.clone(),
            bucket: text(location, "bucket").into(),
            key: text(location, "key").into(),
            output: String::new(),
            revision: revision
                .map_or("", |found| text(found, "revisionId"))
                .into(),
        };
        let mut artifacts = Vec::new();
        if let Some(output) = action.outputs.first() {
            pipeline.output = self.artifact_key(plan, output)?;
            artifacts.push(artifact(output, &pipeline.bucket, &pipeline.output));
        }
        let mut input = json!({"projectName": project});
        match variables(action.option("EnvironmentVariables")) {
            Ok(None) => {}
            Ok(Some(variables)) => input["environmentVariablesOverride"] = variables,
            // The value of a variable broke the JSON text.
            Err(reason) => {
                return failed(
                    "ConfigurationError",
                    format!("The configuration of the action is invalid: {reason}."),
                );
            }
        }
        let buildspec = action.option("BuildspecOverride");
        if !buildspec.is_empty() {
            input["buildspecOverride"] = buildspec.into();
        }
        match self.admit(project, &input, &pipeline) {
            Ok(id) => Ok(Admitted { id, artifacts }),
            Err(Error::Modeled(refusal)) if refusal.fault.kind != "internal" => failed(
                "ConfigurationError",
                format!("Error calling startBuild: {}", refusal.fault.message),
            ),
            Err(error) => Err(error.into()),
        }
    }

    fn admit(&self, project: &str, input: &Value, pipeline: &Pipeline) -> Result<String> {
        let data = serde_json::to_vec(input).map_err(|_| broken("invalid input of a build"))?;
        let mut input = json_object(&data).map_err(Failure::from)?;
        start::check(&mut input)?;
        let fingerprint = store::digest(&Raw::Object(input.clone())).map_err(Failure::from)?;
        let mut scope = Scope {
            region: self.region,
            account: self.account,
            now: self.now,
            entropy: &mut self.entropy(),
            platform: self.platform,
            extensions: self.extensions,
        };
        let start = Start {
            project,
            input: &input,
            token: "",
            fingerprint: &fingerprint,
            pipeline: Some(pipeline),
        };
        let admission = admit::admit(&mut scope, self.tx, &start)?;
        let id = admission.build.id.clone();
        self.builds
            .borrow_mut()
            .push((pipeline.name.clone(), admission));
        Ok(id)
    }

    /// End the actions whose build has ended, and continue to read a repository
    /// for a source action that no work of this process belongs to.
    pub fn end_builds(&self, pipeline: &Row, now: i64) -> Result<()> {
        for mut open in self.open(&pipeline.arn)? {
            if !open.detail["fetch"].is_null() {
                self.orders.borrow_mut().push(Order {
                    region: self.region.into(),
                    pipeline: pipeline.name.clone(),
                    id: open.id,
                    action: open.action,
                    fetch: Fetch::of(&open.detail["fetch"])?,
                });
                continue;
            }
            let result = &open.detail["output"]["executionResult"];
            let id = text(result, "externalExecutionId");
            let build = codebuild::find(self.tx, self.region, id, now)?;
            if let Some((status, at)) = end(&mut open.detail, build.as_ref(), now) {
                self.end_action(open.seq, status, at, &open.detail)?;
                self.touch(open.execution, at)?;
            }
        }
        Ok(())
    }

    fn open(&self, pipeline: &str) -> Result<Vec<Open>> {
        let mut statement = self.tx.prepare(
            "SELECT seq,execution,id,action,detail FROM aws_codepipeline_actions WHERE pipeline=? AND status='InProgress' AND token IS NULL ORDER BY seq",
        )?;
        let mut rows = statement.query(params![pipeline])?;
        let mut open = Vec::new();
        while let Some(row) = rows.next()? {
            open.push(Open {
                seq: row.get(0)?,
                execution: row.get(1)?,
                id: row.get(2)?,
                action: row.get(3)?,
                detail: detail(&row.get::<_, String>(4)?)?,
            });
        }
        Ok(open)
    }
}

/// Add the end of a build to the detail of its action. The answer is the status
/// of the action and the time of its end, or none while the build goes on.
fn end(detail: &mut Value, build: Option<&Build>, now: i64) -> Option<(&'static str, i64)> {
    let (at, message) = match build.map(|build| (build, build.view(now))) {
        None => (now, "The build does not exist any more.".into()),
        Some((_, view)) if !view.complete => return None,
        Some((build, view)) if view.status == "SUCCEEDED" => {
            let artifacts = detail["artifacts"].take();
            detail["output"]["outputArtifacts"] = artifacts;
            detail["output"]["outputVariables"] = match &build.steps {
                Steps::Contained(course) => course
                    .exported
                    .iter()
                    .map(|variable| (variable.name.clone(), variable.value.as_str().into()))
                    .collect::<serde_json::Map<_, _>>(),
                Steps::Interpreted(_) => Default::default(),
            }
            .into();
            forget(detail);
            return Some(("Succeeded", view.end));
        }
        Some((_, view)) => {
            let mut message = format!("Build terminated with state: {}", view.status);
            if let Some(phase) = view.phases.iter().find(|phase| phase.status != "SUCCEEDED") {
                message += &format!(
                    ". Phase: {}, Code: {}, Message: {}",
                    phase.kind, phase.code, phase.message
                );
            }
            (view.end, message)
        }
    };
    detail["output"]["executionResult"]["errorDetails"] =
        json!({"code": "JobFailed", "message": message});
    forget(detail);
    Some(("Failed", at))
}

/// The artifacts that an action in progress was to give are not part of its
/// history.
fn forget(detail: &mut Value) {
    if let Some(detail) = detail.as_object_mut() {
        detail.remove("artifacts");
    }
}
