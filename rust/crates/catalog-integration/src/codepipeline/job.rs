//! One change of pipelines inside the transaction of its caller.
use super::{
    broken,
    plan::Plan,
    work::{Order, Sources},
};
use http::Extensions;
use rusqlite::Transaction;
use serde_json::{Value, json};
use std::{cell::RefCell, ops::Deref, sync::Arc};
use tenka_sim_aws_catalog::{
    attach::{Allows, ObjectFault, PipelineStore, Platform, fault},
    generate::Generator,
    references::{Error, Result},
    store::{self, Row, read},
    value::{Failure, stamp},
};
use tenka_sim_catalog_compute::codebuild::admit::Admission;
use time::OffsetDateTime;

/// What a change of pipelines works with besides the database.
pub struct Scene<'a> {
    pub region: &'a str,
    pub account: &'a str,
    /// In milliseconds.
    pub now: OffsetDateTime,
    /// False when the host has no random bytes.
    pub random: &'a dyn Fn(&mut [u8]) -> bool,
    /// The stores of the actions and the roles of their builds.
    pub platform: &'a dyn Platform,
    /// What the host gives to each request. AWS CodeBuild finds its containers
    /// there.
    pub extensions: &'a Extensions,
    pub sources: &'a Arc<Sources>,
}

pub struct Job<'a, 'c> {
    pub tx: &'a Transaction<'c>,
    scene: &'a Scene<'a>,
    /// The repositories to read once the transaction has committed.
    pub orders: RefCell<Vec<Order>>,
    /// The builds to run then, each with its pipeline.
    pub builds: RefCell<Vec<(String, Admission)>>,
}
impl<'a> Deref for Job<'a, '_> {
    type Target = Scene<'a>;
    fn deref(&self) -> &Scene<'a> {
        self.scene
    }
}

impl Scene<'_> {
    /// Run a change in this transaction. Work that it asks for begins only
    /// when the change is stored. A build that is dropped before gives its
    /// place among the containers back.
    pub fn change<'c, T>(
        &self,
        tx: Transaction<'c>,
        commit: impl FnOnce(Transaction<'c>) -> store::Result<()>,
        change: impl FnOnce(&Job<'_, 'c>) -> Result<T>,
    ) -> Result<T> {
        let job = Job {
            tx: &tx,
            scene: self,
            orders: RefCell::default(),
            builds: RefCell::default(),
        };
        let value = change(&job)?;
        let (orders, builds) = (job.orders.into_inner(), job.builds.into_inner());
        commit(tx)?;
        for (pipeline, build) in builds {
            let (region, sources) = (self.region.to_owned(), self.sources.clone());
            build.launch(Some(Box::new(move || sources.wake(region, pipeline))));
        }
        self.sources.add(orders);
        Ok(value)
    }
}

/// Why an action failed. It ends the action and never the request.
#[derive(Debug)]
pub struct Failed {
    pub code: &'static str,
    pub message: String,
}

/// What stops the work of an action.
pub enum Halt {
    Failed(Failed),
    Error(Error),
}
impl<E: Into<Error>> From<E> for Halt {
    fn from(error: E) -> Self {
        Self::Error(error.into())
    }
}
pub type Acted<T> = std::result::Result<T, Halt>;

pub fn failed<T>(code: &'static str, message: impl Into<String>) -> Acted<T> {
    Err(Halt::Failed(Failed {
        code,
        message: message.into(),
    }))
}

/// Tell the failure of an action from an error of the request.
pub fn settle<T>(acted: Acted<T>) -> Result<std::result::Result<T, Failed>> {
    match acted {
        Ok(value) => Ok(Ok(value)),
        Err(Halt::Failed(failed)) => Ok(Err(failed)),
        Err(Halt::Error(error)) => Err(error),
    }
}

/// What an action that succeeded gives to later ones and to the history.
#[derive(Debug, Default)]
pub struct Outcome {
    pub artifacts: Vec<Value>,
    pub variables: Option<Value>,
    pub revision: Option<Value>,
}

/// Add the end of an action to its stored detail. The answer is its status.
pub fn record(detail: &mut Value, ended: std::result::Result<Outcome, Failed>) -> &'static str {
    match ended {
        Err(Failed { code, message }) => {
            detail["output"] = json!({
                "executionResult": {"errorDetails": {"code": code, "message": message}},
            });
            "Failed"
        }
        Ok(outcome) => {
            let mut output = json!({"outputArtifacts": outcome.artifacts});
            if let Some(variables) = outcome.variables {
                output["outputVariables"] = variables;
            }
            detail["output"] = output;
            if let Some(revision) = outcome.revision {
                detail["revision"] = revision;
            }
            "Succeeded"
        }
    }
}

pub fn artifact(name: &str, bucket: &str, key: &str) -> Value {
    json!({"name": name, "s3location": {"bucket": bucket, "key": key}})
}

pub fn s3_arn(bucket: &str, key: &str) -> String {
    match key {
        "" => format!("arn:aws:s3:::{bucket}"),
        _ => format!("arn:aws:s3:::{bucket}/{key}"),
    }
}

pub fn no_pipeline() -> Failure {
    fault(
        "notfound",
        "PipelineNotFoundException",
        "The pipeline does not exist in this Region.",
    )
}

pub fn pipeline_arn(region: &str, account: &str, name: &str) -> String {
    format!("arn:aws:codepipeline:{region}:{account}:{name}")
}

/// The row of a pipeline, or none when it does not exist.
pub fn pipeline(db: &rusqlite::Connection, arn: &str) -> Result<Option<Row>> {
    match read::find_arn(db, super::SERVICE, arn) {
        Ok(row) => Ok(Some(row)),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        Err(error) => Err(error.into()),
    }
}

impl Job<'_, '_> {
    pub fn arn(&self, name: &str) -> String {
        pipeline_arn(self.region, self.account, name)
    }

    pub fn millis(&self) -> i64 {
        (self.now.unix_timestamp_nanos() / 1_000_000) as i64
    }

    /// The random bytes of the host as a generator takes them.
    pub fn entropy(&self) -> impl FnMut(&mut [u8]) -> std::result::Result<(), String> {
        |bytes| {
            if (self.random)(bytes) {
                Ok(())
            } else {
                Err("no random bytes".to_owned())
            }
        }
    }

    pub fn issue(&self, format: &str) -> Result<String> {
        Generator::parse(format)
            .and_then(|generator| generator.issue("", &mut self.entropy()))
            .map_err(|_| broken("no identifier"))
    }

    /// Run a change on a pipeline that was brought to rest at this time.
    pub fn with<T>(&self, name: &str, change: impl FnOnce(&Row) -> Result<T>) -> Result<T> {
        let row = pipeline(self.tx, &self.arn(name))?.ok_or_else(no_pipeline)?;
        self.advance(&row)?;
        change(&row)
    }

    pub fn stores(&self) -> Result<&dyn PipelineStore> {
        self.platform
            .pipelines()
            .ok_or_else(|| broken("the store of pipeline actions is not configured"))
    }

    /// What the policy of the pipeline role allows.
    pub fn role(&self, plan: &Plan) -> Acted<Allows> {
        let allows = self
            .stores()?
            .role(self.tx, &self.arn(&plan.name), &plan.role)?;
        match allows {
            Some(allows) => Ok(allows),
            None => failed(
                "PermissionError",
                format!(
                    "The pipeline role {} does not exist in the local IAM store or does not trust codepipeline.amazonaws.com.",
                    plan.role
                ),
            ),
        }
    }

    /// Store one object under a savepoint, so a refused write leaves the
    /// bucket exactly as it was.
    pub fn write(&self, bucket: &str, key: &str, data: &[u8]) -> Acted<()> {
        let stores = self.stores()?;
        self.tx.execute_batch("SAVEPOINT cp_write")?;
        let refused = match stores.write(self.tx, self.region, bucket, key, data) {
            Ok(()) => None,
            Err(ObjectFault::NoBucket) => Some((
                "ConfigurationError",
                format!("The bucket {bucket} does not exist in this Region."),
            )),
            Err(ObjectFault::Key) => Some((
                "ConfigurationError",
                format!(
                    "The object key for bucket {bucket} is not printable UTF-8 of at most 1024 bytes."
                ),
            )),
            Err(ObjectFault::Full) => Some((
                "JobFailed",
                format!("The local S3 store refused the object {key} in bucket {bucket}."),
            )),
            Err(ObjectFault::NoObject) => return Err(broken("a write needs no object").into()),
            Err(ObjectFault::Failed(failure)) => return Err(failure.into()),
        };
        if refused.is_some() {
            self.tx.execute_batch("ROLLBACK TO cp_write")?;
        }
        self.tx.execute_batch("RELEASE cp_write")?;
        match refused {
            Some((code, message)) => failed(code, message),
            None => Ok(()),
        }
    }
}

/// A time of the state in the answers.
pub fn time(millis: i64) -> String {
    let time = OffsetDateTime::from_unix_timestamp_nanos(i128::from(millis) * 1_000_000);
    stamp::format(time.unwrap_or(OffsetDateTime::UNIX_EPOCH))
}
