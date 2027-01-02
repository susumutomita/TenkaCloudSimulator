//! Source actions that read a repository through a connection of AWS
//! CodeConnections, and the start of executions.
use super::{
    Result,
    action::allowed,
    execution::{Execution, detail},
    job::{Acted, Failed, Job, Outcome, failed, record, s3_arn, settle},
    plan::{Action, CLONE_FORMAT, Plan},
    source_key,
    work::{Fetch, NO_REPOSITORIES, Order, Read},
};
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::{fault, plain},
    raw::Raw,
    store::{self, Row, read, write::exactly_one},
    value::Failure,
};
use tenka_sim_rules::aws::codepipeline::use_actions;

// Documented quota, "Quotas in AWS CodePipeline".
const MAX_QUEUED: i64 = 50;

/// The name of an available connection, or why it is not one.
pub fn connection(db: &Connection, arn: &str) -> Result<std::result::Result<String, String>> {
    let row = match read::find_arn(db, "codeconnections", arn) {
        Ok(row) => row,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Ok(Err(format!("The connection {arn} does not exist.")));
        }
        Err(error) => return Err(error.into()),
    };
    let available = Raw::String("AVAILABLE".into());
    if row.document.get("ConnectionStatus") != Some(&available) {
        return Ok(Err(format!(
            "The connection {arn} is not available. Its handshake is not complete."
        )));
    }
    Ok(Ok(row.name))
}

/// What starts an execution.
pub struct Started<'a> {
    pub kind: &'a str,
    pub detail: &'a str,
    pub token: Option<&'a str>,
    /// The commits, and the branches, that a trigger gives source actions.
    pub pins: Value,
}

impl Job<'_, '_> {
    /// Add an execution of a pipeline that can run. The answer is its ID.
    pub fn begin(&self, pipeline: &Row, started: &Started<'_>) -> Result<String> {
        let declaration = plain(&pipeline.document)?;
        let plan = Plan::of(&declaration, self.region).map_err(Failure::from)?;
        if plan.queued && self.active(&pipeline.arn)?.len() as i64 >= MAX_QUEUED {
            return Err(fault(
                "limit",
                "ConcurrentPipelineExecutionsLimitExceededException",
                "The pipeline has reached the limit of 50 concurrent executions.",
            )
            .into());
        }
        let id = self.issue("uuid")?;
        let now = self.millis();
        exactly_one(self.tx.execute(
            "INSERT INTO aws_codepipeline_executions(id,pipeline,version,mode,status,stage,place,trigger_type,trigger_detail,sources,token,start_ms,update_ms)
 VALUES(?,?,?,?,'InProgress',0,'waiting',?,?,?,?,?,?)",
            params![
                id,
                pipeline.arn,
                declaration["version"].as_i64().unwrap_or_default(),
                plan.mode(),
                started.kind,
                started.detail,
                super::stored(&started.pins)?,
                started.token,
                now,
                now
            ],
        ))?;
        Ok(id)
    }

    /// Check a source action as the role of the pipeline.
    pub fn plan_fetch(&self, plan: &Plan, execution: &Execution, action: &Action) -> Acted<Fetch> {
        let allows = self.role(plan)?;
        let arn = action.option("ConnectionArn");
        let uses = use_actions(arn);
        if !uses.iter().any(|verb| allows(verb, arn)) {
            allowed(&allows, plan, uses[0], arn)?;
        }
        let artifact = &action.outputs[0];
        let key = self.artifact_key(plan, artifact)?;
        allowed(&allows, plan, "s3:PutObject", &s3_arn(&plan.bucket, &key))?;
        let name = match connection(self.tx, arn)? {
            Ok(name) if self.sources.repositories.is_some() => name,
            Ok(_) => return failed("ConfigurationError", NO_REPOSITORIES),
            Err(reason) => return failed("ConfigurationError", reason),
        };
        let pins: String = self.tx.query_row(
            "SELECT sources FROM aws_codepipeline_executions WHERE seq=?",
            [execution.seq],
            |row| row.get(0),
        )?;
        let pins = detail(&pins)?;
        let pinned = |member| pins[&action.name][member].as_str();
        Ok(Fetch {
            connection: name,
            arn: arn.into(),
            repository: action.option("FullRepositoryId").into(),
            branch: pinned("branch")
                .unwrap_or_else(|| action.option("BranchName"))
                .into(),
            commit: pinned("commit").unwrap_or_default().into(),
            clone: action.option("OutputArtifactFormat") == CLONE_FORMAT,
            artifact: artifact.clone(),
            bucket: plan.bucket.clone(),
            key,
            source: plan.sources.get(&action.name).cloned().unwrap_or_default(),
        })
    }

    /// End a source action with what was read, unless it was abandoned.
    pub fn fetched(&self, pipeline: &Row, order: &Order, read: &Read) -> Result<()> {
        if let Some(refs) = &read.refs {
            self.remember(pipeline, &order.action, &order.fetch.source, refs, false)?;
        }
        let open = self
            .tx
            .query_row(
                "SELECT seq,execution,detail FROM aws_codepipeline_actions WHERE id=? AND status='InProgress'",
                [&order.id],
                |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
            )
            .optional()?;
        let Some((seq, execution, text)) = open else {
            return Ok(());
        };
        let (seq, execution, text): (i64, i64, String) = (seq, execution, text);
        let ended = match &read.commit {
            Ok(commit) => settle(
                self.write(&order.fetch.bucket, &order.fetch.key, &commit.data)
                    .map(|()| order.fetch.outcome(commit)),
            )?,
            Err(Failed { code, message }) => Err(Failed {
                code,
                message: message.clone(),
            }),
        };
        let mut detail = detail(&text)?;
        if let Value::Object(members) = &mut detail {
            members.remove("fetch");
        }
        let status = record(&mut detail, ended);
        let now = self.millis();
        self.end_action(seq, status, now, &detail)?;
        self.touch(execution, now)?;
        self.advance(pipeline)
    }

    /// Store the refs that were seen: the first ones of a source, or with
    /// `replace` always the newest. An update of the pipeline during the read
    /// can have changed the source. The refs then say nothing about it.
    pub fn remember(
        &self,
        pipeline: &Row,
        action: &str,
        source: &str,
        refs: &BTreeMap<String, String>,
        replace: bool,
    ) -> Result<()> {
        if source != source_key(&plain(&pipeline.document)?, action) {
            return Ok(());
        }
        self.tx.execute(
            "INSERT INTO aws_codepipeline_sources(pipeline,action,source,refs) VALUES(?,?,?,?)
 ON CONFLICT(pipeline,action) DO UPDATE SET source=excluded.source,refs=excluded.refs WHERE ? OR source<>excluded.source",
            params![
                pipeline.arn,
                action,
                source,
                super::stored(&json!(refs))?,
                replace
            ],
        )?;
        Ok(())
    }
}

impl Fetch {
    /// What the action gives to later ones once its artifact is stored.
    fn outcome(&self, commit: &super::work::Found) -> Outcome {
        Outcome {
            artifacts: vec![super::job::artifact(
                &self.artifact,
                &self.bucket,
                &self.key,
            )],
            variables: Some(json!({
                "AuthorDate": commit.authored,
                "BranchName": self.branch,
                "CommitId": commit.id,
                "CommitMessage": commit.message,
                "ConnectionArn": self.arn,
                "FullRepositoryName": self.repository,
            })),
            revision: Some(json!({"name": self.artifact, "revisionId": commit.id})),
        }
    }
}
