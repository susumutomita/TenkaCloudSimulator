//! Start the actions of a stage. Those of Amazon S3 end in the transaction. An
//! approval stays in progress with a token and a deadline, a build until it
//! ends, and a source with a connection until its repository was read.
use super::{
    Result,
    execution::Execution,
    job::{Acted, Failed, Job, Outcome, artifact, failed, record, s3_arn, settle},
    json::text,
    plan::{Action, CONNECTION_SOURCE, Plan, resolve},
    stored,
    work::Order,
};
use rusqlite::params;
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{Allows, ObjectFault},
    rds::clock,
    store::write::exactly_one,
    value::stamp,
};
use tenka_sim_rules::aws::codepipeline::prefix;

/// What an action left when its start was stored.
enum State {
    Ended(std::result::Result<Outcome, Failed>),
    Approval {
        token: String,
        deadline: i64,
    },
    /// A build or a read of a repository goes on.
    Open,
}

fn denied<T>(plan: &Plan, action: &str, resource: &str) -> Acted<T> {
    failed(
        "PermissionError",
        format!(
            "The policy of the pipeline role {} does not allow {action} on {resource}.",
            plan.role
        ),
    )
}

/// Refuse the action without this permission of the pipeline role.
pub fn allowed(allows: &Allows, plan: &Plan, action: &str, resource: &str) -> Acted<()> {
    if allows(action, resource) {
        Ok(())
    } else {
        denied(plan, action, resource)
    }
}

impl Job<'_, '_> {
    pub fn run_action(
        &self,
        plan: &Plan,
        execution: &Execution,
        stage: &str,
        action: &Action,
    ) -> Result<()> {
        let id = self.issue("uuid")?;
        let now = self.millis();
        let (artifacts, mut variables) = self.produced(execution.seq)?;
        variables.insert(
            "codepipeline".into(),
            json!({"PipelineExecutionId": execution.id}),
        );
        let (config, missing) = resolve(&action.config, &variables);
        // The plan guarantees that an earlier action produced each of them.
        let inputs: Vec<_> = action
            .inputs
            .iter()
            .map(|name| artifacts.get(name).cloned().unwrap_or_default())
            .collect();
        let mut input = json!({
            "actionTypeId": {
                "category": action.category,
                "owner": "AWS",
                "provider": action.provider,
                "version": "1",
            },
            "configuration": action.config,
            "resolvedConfiguration": config,
            "region": self.region,
            "inputArtifacts": inputs,
        });
        if !action.namespace.is_empty() {
            input["namespace"] = action.namespace.as_str().into();
        }
        let mut detail = json!({"input": input, "output": {}});
        let resolved = Action {
            config,
            ..action.clone()
        };
        let state = match missing {
            Some(variable) => State::Ended(Err(Failed {
                code: "ConfigurationError",
                message: format!("The variable {variable} was not produced by an earlier action."),
            })),
            None => self.begin_action(plan, execution, &resolved, &id, &inputs, &mut detail)?,
        };
        let (status, token, deadline) = match state {
            State::Ended(ended) => (record(&mut detail, ended), None, None),
            State::Approval { token, deadline } => ("InProgress", Some(token), Some(deadline)),
            State::Open => ("InProgress", None, None),
        };
        exactly_one(self.tx.execute(
            "INSERT INTO aws_codepipeline_actions(id,execution,pipeline,stage,action,status,start_ms,update_ms,deadline_ms,token,detail)
 VALUES(?,?,(SELECT pipeline FROM aws_codepipeline_executions WHERE seq=?),?,?,?,?,?,?,?,?)",
            params![
                id,
                execution.seq,
                execution.seq,
                stage,
                action.name,
                status,
                now,
                now,
                deadline,
                token,
                stored(&detail)?
            ],
        ))?;
        self.touch(execution.seq, now)
    }

    fn begin_action(
        &self,
        plan: &Plan,
        execution: &Execution,
        action: &Action,
        id: &str,
        inputs: &[Value],
        detail: &mut Value,
    ) -> Result<State> {
        let input = inputs.first().unwrap_or(&Value::Null);
        Ok(match (action.category.as_str(), action.kind().as_str()) {
            ("Approval", _) => State::Approval {
                token: self.issue("uuid")?,
                deadline: self.millis() + action.timeout * 60_000,
            },
            (_, CONNECTION_SOURCE) => match settle(self.plan_fetch(plan, execution, action))? {
                Ok(fetch) => {
                    detail["fetch"] = fetch.stored();
                    self.orders.borrow_mut().push(Order {
                        region: self.region.into(),
                        pipeline: plan.name.clone(),
                        id: id.into(),
                        action: action.name.clone(),
                        fetch,
                    });
                    State::Open
                }
                Err(failed) => State::Ended(Err(failed)),
            },
            ("Source", _) => State::Ended(settle(self.source(plan, action))?),
            ("Deploy", _) => State::Ended(settle(self.deploy(plan, action, input))?),
            _ => match settle(self.build(plan, execution, action, input))? {
                Ok(build) => {
                    detail["artifacts"] = build.artifacts.into();
                    detail["output"] =
                        json!({"executionResult": {"externalExecutionId": build.id}});
                    State::Open
                }
                Err(failed) => State::Ended(Err(failed)),
            },
        })
    }

    pub fn artifact_key(&self, plan: &Plan, name: &str) -> Result<String> {
        Ok(format!(
            "{}/{}/{}",
            prefix(&plan.name, 20),
            prefix(name, 10),
            self.issue("hex:32")?
        ))
    }

    /// Copy the current version of the source object into the artifact bucket.
    /// Its version ID and ETag are the source revision.
    fn source(&self, plan: &Plan, action: &Action) -> Acted<Outcome> {
        let (bucket, key) = (action.option("S3Bucket"), action.option("S3ObjectKey"));
        let allows = self.role(plan)?;
        for (verb, key) in [
            ("s3:GetBucketVersioning", ""),
            ("s3:GetObject", key),
            ("s3:GetObjectVersion", key),
        ] {
            allowed(&allows, plan, verb, &s3_arn(bucket, key))?;
        }
        let stores = self.stores()?;
        match stores.versioned(self.tx, self.region, bucket) {
            Ok(true) => {}
            Ok(false) => {
                return failed(
                    "ConfigurationError",
                    format!("The source bucket {bucket} does not have versioning enabled."),
                );
            }
            Err(ObjectFault::NoBucket) => {
                return failed(
                    "ConfigurationError",
                    format!("The source bucket {bucket} does not exist in this Region."),
                );
            }
            Err(fault) => return Err(unexpected(fault).into()),
        }
        let object = match stores.read(self.tx, self.region, bucket, key) {
            Ok(object) => object,
            Err(ObjectFault::NoObject) => {
                return failed(
                    "ConfigurationError",
                    format!("The source object {key} does not exist in bucket {bucket}."),
                );
            }
            Err(fault) => return Err(unexpected(fault).into()),
        };
        let name = &action.outputs[0];
        let place = self.artifact_key(plan, name)?;
        allowed(&allows, plan, "s3:PutObject", &s3_arn(&plan.bucket, &place))?;
        self.write(&plan.bucket, &place, &object.data)?;
        let etag = object.etag.trim_matches('"');
        Ok(Outcome {
            artifacts: vec![artifact(name, &plan.bucket, &place)],
            variables: Some(json!({
                "BucketName": bucket,
                "ObjectKey": key,
                "VersionId": object.version,
                "ETag": etag,
            })),
            revision: Some(json!({
                "name": name,
                "revisionId": object.version,
                "revisionChangeIdentifier": etag,
                "created": stamp::format(clock(object.modified)),
            })),
        })
    }

    /// Copy a stored artifact to the bucket and the key of the action.
    fn deploy(&self, plan: &Plan, action: &Action, input: &Value) -> Acted<Outcome> {
        let location = &input["s3location"];
        let (from, place) = (text(location, "bucket"), text(location, "key"));
        let (bucket, key) = (action.option("BucketName"), action.option("ObjectKey"));
        let allows = self.role(plan)?;
        allowed(&allows, plan, "s3:GetObject", &s3_arn(from, place))?;
        allowed(&allows, plan, "s3:PutObject", &s3_arn(bucket, key))?;
        let object = match self.stores()?.read(self.tx, self.region, from, place) {
            Ok(object) => object,
            Err(ObjectFault::NoObject | ObjectFault::NoBucket) => {
                return failed(
                    "JobFailed",
                    format!(
                        "The input artifact {} is no longer in the artifact bucket {from}.",
                        action.inputs[0]
                    ),
                );
            }
            Err(fault) => return Err(unexpected(fault).into()),
        };
        self.write(bucket, key, &object.data)?;
        Ok(Outcome::default())
    }
}

/// A store that cannot answer stops the request and not only the action.
fn unexpected(fault: ObjectFault) -> tenka_sim_aws_catalog::references::Error {
    match fault {
        ObjectFault::Failed(failure) => failure.into(),
        _ => super::broken("the store of pipeline actions did not answer"),
    }
}
