//! The rows of executions and of the actions that they ran.
use super::{
    Result, broken,
    job::{Job, time},
    json::text,
};
use rusqlite::{OptionalExtension, Row, ToSql, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::store::write::exactly_one;

// Simulator bound of the finished executions of one pipeline.
const KEPT: i64 = 1000;
const HISTORY_MONTHS: i32 = 12;

pub struct Execution {
    pub seq: i64,
    pub id: String,
    pub version: i64,
    pub mode: String,
    pub status: String,
    /// The place of its stage in the declaration.
    pub stage: usize,
    pub place: String,
    pub ending: String,
    pub stop_reason: Option<String>,
    pub trigger: String,
    pub triggered: String,
    pub start: i64,
    pub update: i64,
}

const COLUMNS: &str = "seq,id,version,mode,status,stage,place,ending,stop_reason,trigger_detail,trigger_type,start_ms,update_ms";

impl Execution {
    fn scan(row: &Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            seq: row.get(0)?,
            id: row.get(1)?,
            version: row.get(2)?,
            mode: row.get(3)?,
            status: row.get(4)?,
            stage: usize::from(row.get::<_, u16>(5)?),
            place: row.get(6)?,
            ending: row.get(7)?,
            stop_reason: row.get(8)?,
            trigger: row.get(9)?,
            triggered: row.get(10)?,
            start: row.get(11)?,
            update: row.get(12)?,
        })
    }

    pub fn trigger(&self) -> Value {
        json!({"triggerType": self.triggered, "triggerDetail": self.trigger})
    }

    pub fn summary(&self, sources: Vec<Value>) -> Value {
        let mut summary = json!({
            "pipelineExecutionId": self.id,
            "status": self.status,
            "startTime": time(self.start),
            "lastUpdateTime": time(self.update),
            "sourceRevisions": sources,
            "trigger": self.trigger(),
            "executionMode": self.mode,
            "executionType": "STANDARD",
        });
        if let Some(reason) = &self.stop_reason {
            summary["stopTrigger"] = json!({"reason": reason});
        }
        summary
    }
}

/// The stored detail of an action.
pub fn detail(text: &str) -> Result<Value> {
    serde_json::from_str(text)
        .ok()
        .filter(Value::is_object)
        .ok_or_else(|| broken("invalid stored action execution"))
}

/// The source revisions that an execution recorded.
#[derive(Default)]
pub struct Revisions {
    pub artifacts: Vec<Value>,
    pub sources: Vec<Value>,
}

impl Job<'_, '_> {
    fn executions(&self, rest: &str, args: &[&dyn ToSql]) -> Result<Vec<Execution>> {
        let sql = format!("SELECT {COLUMNS} FROM aws_codepipeline_executions e WHERE {rest}");
        let mut statement = self.tx.prepare(&sql)?;
        let rows = statement.query_map(args, Execution::scan)?;
        Ok(rows.collect::<rusqlite::Result<_>>()?)
    }

    pub fn execution(&self, arn: &str, id: &str) -> Result<Option<Execution>> {
        Ok(self
            .executions("pipeline=? AND id=?", params![arn, id])?
            .pop())
    }

    pub fn active(&self, arn: &str) -> Result<Vec<Execution>> {
        self.executions("pipeline=? AND place<>'done' ORDER BY seq", params![arn])
    }

    /// The executions below a place in the history, the newest first. With a
    /// stage only those of this version that succeeded in it.
    pub fn history(
        &self,
        arn: &str,
        below: i64,
        succeeded: Option<(&str, i64)>,
        limit: i64,
    ) -> Result<Vec<Execution>> {
        let (stage, version) = succeeded.unwrap_or_default();
        self.executions(
            "pipeline=? AND (?=0 OR seq<?) AND (?='' OR version=? AND EXISTS(SELECT 1 FROM aws_codepipeline_stage_runs s WHERE s.execution=e.seq AND s.stage=? AND s.status='Succeeded')) ORDER BY seq DESC LIMIT ?",
            params![arn, below, below, stage, version, stage, limit],
        )
    }

    pub fn revisions(&self, execution: i64) -> Result<Revisions> {
        let mut statement = self.tx.prepare(
            "SELECT action,detail FROM aws_codepipeline_actions WHERE execution=? ORDER BY seq",
        )?;
        let mut rows = statement.query([execution])?;
        let mut revisions = Revisions::default();
        while let Some(row) = rows.next()? {
            let mut detail = detail(&row.get::<_, String>(1)?)?;
            let revision = detail["revision"].take();
            if revision.is_object() {
                revisions.sources.push(json!({
                    "actionName": row.get::<_, String>(0)?,
                    "revisionId": revision["revisionId"],
                }));
                revisions.artifacts.push(revision);
            }
        }
        Ok(revisions)
    }

    fn succeeded(&self, execution: i64) -> Result<Vec<Value>> {
        let mut statement = self.tx.prepare(
            "SELECT detail FROM aws_codepipeline_actions WHERE execution=? AND status='Succeeded' ORDER BY seq",
        )?;
        let mut rows = statement.query([execution])?;
        let mut details = Vec::new();
        while let Some(row) = rows.next()? {
            details.push(detail(&row.get::<_, String>(0)?)?);
        }
        Ok(details)
    }

    /// Where the output artifacts of an execution were stored, and the
    /// variables of its actions by their namespaces.
    pub fn produced(
        &self,
        execution: i64,
    ) -> Result<(BTreeMap<String, Value>, BTreeMap<String, Value>)> {
        let (mut artifacts, mut variables) = (BTreeMap::new(), BTreeMap::new());
        for mut detail in self.succeeded(execution)? {
            if let Value::Array(stored) = detail["output"]["outputArtifacts"].take() {
                for artifact in stored {
                    artifacts.insert(text(&artifact, "name").to_owned(), artifact);
                }
            }
            variables.insert(
                text(&detail["input"], "namespace").to_owned(),
                detail["output"]["outputVariables"].take(),
            );
        }
        Ok((artifacts, variables))
    }

    pub fn touch(&self, execution: i64, at: i64) -> Result<()> {
        exactly_one(self.tx.execute(
            "UPDATE aws_codepipeline_executions SET update_ms=? WHERE seq=?",
            params![at, execution],
        ))?;
        Ok(())
    }

    /// Trim the history after all transitions of a request. An approval that
    /// expires now can already be outside the documented 12 months.
    pub fn prune(&self, arn: &str) -> Result<()> {
        self.tx.execute(
            "DELETE FROM aws_codepipeline_executions WHERE pipeline=? AND place='done' AND start_ms<=?",
            params![arn, self.cutoff()],
        )?;
        self.tx.execute(
            "DELETE FROM aws_codepipeline_executions WHERE pipeline=? AND place='done' AND seq NOT IN
 (SELECT seq FROM aws_codepipeline_executions WHERE pipeline=? AND place='done' ORDER BY seq DESC LIMIT ?)",
            params![arn, arn, KEPT],
        )?;
        Ok(())
    }

    /// The same day and time 12 months ago. A day that this month does not
    /// have counts on into the next one.
    fn cutoff(&self) -> i64 {
        let date = self.now.date();
        let first = date
            .replace_day(1)
            .and_then(|date| date.replace_year(date.year() - HISTORY_MONTHS / 12))
            .unwrap_or(date);
        let days = time::Duration::days(i64::from(date.day()) - 1);
        let cutoff = self.now.replace_date(first) + days;
        (cutoff.unix_timestamp_nanos() / 1_000_000) as i64
    }

    pub fn find<T: rusqlite::types::FromSql>(
        &self,
        sql: &str,
        args: &[&dyn ToSql],
    ) -> Result<Option<T>> {
        Ok(self.tx.query_row(sql, args, |row| row.get(0)).optional()?)
    }
}
