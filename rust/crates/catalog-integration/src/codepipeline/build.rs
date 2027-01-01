//! Build and test actions run as container builds of AWS CodeBuild.
use super::{
    Result,
    execution::{Execution, detail},
    job::{Acted, Job, failed},
    plan::{Action, Plan},
    work::{Fetch, Order},
};
use rusqlite::params;
use serde_json::Value;
use tenka_sim_aws_catalog::store::Row;

/// A build that was admitted for an action.
pub struct Admitted {
    pub id: String,
    pub artifacts: Vec<Value>,
}

struct Open {
    id: String,
    action: String,
    detail: Value,
}

impl Job<'_, '_> {
    /// Admit the build of an action. It runs once the transaction committed.
    pub fn build(
        &self,
        _plan: &Plan,
        _execution: &Execution,
        _action: &Action,
        _source: &Value,
    ) -> Acted<Admitted> {
        failed(
            "ConfigurationError",
            "The simulator was started without an engine for container builds.",
        )
    }

    /// End the actions whose build has ended, and continue to read a repository
    /// for a source action that no work of this process belongs to.
    pub fn end_builds(&self, pipeline: &Row, _now: i64) -> Result<()> {
        let mut statement = self.tx.prepare(
            "SELECT id,action,detail FROM aws_codepipeline_actions WHERE pipeline=? AND status='InProgress' AND token IS NULL ORDER BY seq",
        )?;
        let mut rows = statement.query(params![pipeline.arn])?;
        let mut open = Vec::new();
        while let Some(row) = rows.next()? {
            open.push(Open {
                id: row.get(0)?,
                action: row.get(1)?,
                detail: detail(&row.get::<_, String>(2)?)?,
            });
        }
        for action in open {
            if !action.detail["fetch"].is_null() {
                self.orders.borrow_mut().push(Order {
                    region: self.region.into(),
                    pipeline: pipeline.name.clone(),
                    id: action.id,
                    action: action.action,
                    fetch: Fetch::of(&action.detail["fetch"])?,
                });
            }
        }
        Ok(())
    }
}
