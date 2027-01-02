//! What the history and the state of a pipeline answer.
use super::{
    Result,
    execution::detail,
    job::{Job, time},
    json::{list, text},
    serve::{Query, arn, with},
};
use rusqlite::{ToSql, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::{Input, fault, plain, reply},
    dispatch::Fields,
    project::Projection,
    raw::Fault,
    store::{
        fingerprint,
        page::{page_after, page_token},
    },
    value::Failure,
};

const PAGE: i64 = 100;

fn no_execution() -> Failure {
    fault(
        "notfound",
        "PipelineExecutionNotFoundException",
        "The pipeline execution does not exist in the history of this pipeline.",
    )
}

pub fn execution(
    q: &mut Query<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = plain(q.input)?;
    let name = text(&input, "pipelineName");
    let arn = arn(q, name);
    q.auth.authorize(&arn)?;
    let found = with(q, name, |job, row| {
        let execution = job
            .execution(&row.arn, text(&input, "pipelineExecutionId"))?
            .ok_or_else(no_execution)?;
        Ok(json!({
            "pipelineName": name,
            "pipelineVersion": execution.version,
            "pipelineExecutionId": execution.id,
            "status": execution.status,
            "artifactRevisions": job.revisions(execution.seq)?.artifacts,
            "trigger": execution.trigger(),
            "executionMode": execution.mode,
            "executionType": "STANDARD",
        }))
    })?;
    reply(q, &json!({"pipelineExecution": found}))
}

/// The page that a request asks for.
struct Page {
    operation: String,
    region: String,
    scope: String,
    limit: i64,
    /// The sequence number that the page continues below, or 0.
    below: i64,
}
impl Page {
    fn of(q: &Query<'_, '_, '_, '_>, request: &Input, input: &Value, arn: &str) -> Result<Self> {
        let fingerprint =
            fingerprint(request, &["nextToken", "maxResults"]).map_err(Failure::from)?;
        let mut page = Self {
            operation: q.call.name.into(),
            region: q.call.region.clone(),
            scope: format!("{arn}\0{fingerprint}"),
            limit: input["maxResults"].as_i64().unwrap_or(PAGE),
            below: 0,
        };
        if let Some(token) = input["nextToken"].as_str() {
            page.below = page_after(token, &page.operation, &page.region, &page.scope)
                .filter(|below| *below > 0)
                .ok_or_else(|| {
                    Failure::from(Fault {
                        kind: "token".into(),
                        message: "The nextToken does not belong to this request.".into(),
                    })
                })?;
        }
        Ok(page)
    }

    /// Cut one item too many, and name the last one that stays.
    fn cut<T>(&self, items: &mut Vec<T>, seq: impl Fn(&T) -> i64, out: &mut Value) {
        if items.len() as i64 > self.limit {
            items.truncate(self.limit as usize);
            let last = items.last().map_or(0, seq);
            out["nextToken"] = page_token(&self.operation, &self.region, &self.scope, last).into();
        }
    }
}

pub fn executions(
    q: &mut Query<'_, '_, '_, '_>,
    request: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = plain(q.input)?;
    let name = text(&input, "pipelineName");
    let arn = arn(q, name);
    q.auth.authorize(&arn)?;
    let page = Page::of(q, request, &input, &arn)?;
    let stage = text(&input["filter"]["succeededInStage"], "stageName");
    let out = with(q, name, |job, row| {
        let version = plain(&row.document)?["version"].as_i64();
        let succeeded = Some((stage, version.unwrap_or_default()));
        let mut found = job.history(&row.arn, page.below, succeeded, page.limit + 1)?;
        let mut out = json!({});
        page.cut(&mut found, |execution| execution.seq, &mut out);
        out["pipelineExecutionSummaries"] = found
            .iter()
            .map(|execution| Ok(execution.summary(job.revisions(execution.seq)?.sources)))
            .collect::<Result<_>>()?;
        Ok(out)
    })?;
    reply(q, &out)
}

struct Ran {
    seq: i64,
    id: String,
    version: i64,
    stage: String,
    action: String,
    status: String,
    start: i64,
    update: i64,
    token: Option<String>,
    summary: String,
    updated_by: String,
    detail: String,
}

impl Job<'_, '_> {
    /// Actions of executions, with those that a retry replaced.
    fn ran(&self, rest: &str, args: &[&dyn ToSql]) -> Result<Vec<Ran>> {
        let sql = format!(
            "SELECT a.seq,a.id,e.version,a.stage,a.action,a.status,a.start_ms,a.update_ms,a.token,a.summary,a.updated_by,a.detail FROM (SELECT * FROM aws_codepipeline_actions UNION ALL SELECT * FROM aws_codepipeline_retried_actions) a JOIN aws_codepipeline_executions e ON e.seq=a.execution WHERE {rest}"
        );
        let mut statement = self.tx.prepare(&sql)?;
        let rows = statement.query_map(args, |row| {
            Ok(Ran {
                seq: row.get(0)?,
                id: row.get(1)?,
                version: row.get(2)?,
                stage: row.get(3)?,
                action: row.get(4)?,
                status: row.get(5)?,
                start: row.get(6)?,
                update: row.get(7)?,
                token: row.get(8)?,
                summary: row.get(9)?,
                updated_by: row.get(10)?,
                detail: row.get(11)?,
            })
        })?;
        Ok(rows.collect::<rusqlite::Result<_>>()?)
    }

    /// The latest run of each stage, and whether it was retried.
    fn runs(&self, arn: &str) -> Result<BTreeMap<String, (Value, bool)>> {
        let mut statement = self.tx.prepare(
            "SELECT s.stage,e.id,s.status,EXISTS(SELECT 1 FROM aws_codepipeline_retried_actions a WHERE a.execution=s.execution AND a.stage=s.stage) FROM aws_codepipeline_stage_runs s JOIN aws_codepipeline_executions e ON e.seq=s.execution
 WHERE s.pipeline=? AND s.seq IN (SELECT max(seq) FROM aws_codepipeline_stage_runs WHERE pipeline=? GROUP BY stage)",
        )?;
        let rows = statement.query_map([arn, arn], |row| {
            let run = json!({
                "pipelineExecutionId": row.get::<_, String>(1)?,
                "status": row.get::<_, String>(2)?,
            });
            Ok((row.get(0)?, (run, row.get(3)?)))
        })?;
        Ok(rows.collect::<rusqlite::Result<_>>()?)
    }
}

/// The latest execution of an action in the state of its stage.
fn latest(ran: &Ran) -> Result<Value> {
    let mut latest = json!({
        "actionExecutionId": ran.id,
        "status": ran.status,
        "lastStatusChange": time(ran.update),
    });
    if !ran.summary.is_empty() {
        latest["summary"] = ran.summary.as_str().into();
    }
    if !ran.updated_by.is_empty() {
        latest["lastUpdatedBy"] = ran.updated_by.as_str().into();
    }
    if let Some(token) = ran.token.as_ref().filter(|_| ran.status == "InProgress") {
        latest["token"] = token.as_str().into();
    }
    let detail = detail(&ran.detail)?;
    let result = &detail["output"]["executionResult"];
    for member in ["errorDetails", "externalExecutionId"] {
        if !result[member].is_null() {
            latest[member] = result[member].clone();
        }
    }
    Ok(latest)
}

pub fn state(
    q: &mut Query<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = plain(q.input)?;
    let name = text(&input, "name");
    let arn = arn(q, name);
    q.auth.authorize(&arn)?;
    let state = with(q, name, |job, row| {
        let declaration = plain(&row.document)?;
        let actions = job.ran(
            "a.pipeline=? AND a.seq IN (SELECT max(seq) FROM aws_codepipeline_actions WHERE pipeline=? GROUP BY stage,action)",
            params![row.arn, row.arn],
        )?;
        let runs = job.runs(&row.arn)?;
        let active = job.active(&row.arn)?;
        let mut stages = Vec::new();
        for (place, declared) in list(&declaration, "stages").iter().enumerate() {
            let stage = text(declared, "name");
            let mut state = json!({"stageName": stage});
            if place > 0 {
                // No operation that disables a transition is served.
                state["inboundTransitionState"] = json!({"enabled": true});
            }
            if let Some((run, retried)) = runs.get(stage) {
                state["latestExecution"] = run.clone();
                if *retried {
                    state["retryStageMetadata"] = json!({
                        "autoStageRetryAttempt": 1,
                        "latestRetryTrigger": "AutomatedStageRetry",
                    });
                }
            }
            let mut inbound = active
                .iter()
                .filter(|execution| execution.place == "waiting" && execution.stage == place)
                .map(|execution| {
                    json!({"pipelineExecutionId": execution.id, "status": execution.status})
                })
                .peekable();
            if inbound.peek().is_some() {
                if declaration["executionMode"] == "QUEUED" {
                    state["inboundExecutions"] = inbound.collect();
                } else {
                    state["inboundExecution"] = inbound.next().into();
                }
            }
            state["actionStates"] = list(declared, "actions")
                .iter()
                .map(|declared| {
                    let action = text(declared, "name");
                    let mut state = json!({"actionName": action});
                    if let Some(ran) = actions
                        .iter()
                        .find(|ran| (ran.stage.as_str(), ran.action.as_str()) == (stage, action))
                    {
                        state["latestExecution"] = latest(ran)?;
                    }
                    Ok(state)
                })
                .collect::<Result<_>>()?;
            stages.push(state);
        }
        Ok(json!({
            "pipelineName": name,
            "pipelineVersion": declaration["version"],
            "stageStates": stages,
            "created": declaration["created"],
            "updated": declaration["updated"],
        }))
    })?;
    reply(q, &state)
}

pub fn actions(
    q: &mut Query<'_, '_, '_, '_>,
    request: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = plain(q.input)?;
    let name = text(&input, "pipelineName");
    let arn = arn(q, name);
    q.auth.authorize(&arn)?;
    let page = Page::of(q, request, &input, &arn)?;
    let execution = input["filter"]["pipelineExecutionId"].as_str();
    let out = with(q, name, |job, row| {
        if let Some(id) = execution
            && job.execution(&row.arn, id)?.is_none()
        {
            return Err(no_execution().into());
        }
        let mut found = job.ran(
            "a.pipeline=? AND (?=0 OR a.seq<?) AND (? IS NULL OR e.id=?) ORDER BY a.seq DESC LIMIT ?",
            params![
                row.arn,
                page.below,
                page.below,
                execution,
                execution,
                page.limit + 1
            ],
        )?;
        let mut out = json!({});
        page.cut(&mut found, |ran| ran.seq, &mut out);
        out["actionExecutionDetails"] = found
            .iter()
            .map(|ran| {
                let mut stored = detail(&ran.detail)?;
                let mut detail = json!({
                    "actionExecutionId": ran.id,
                    "pipelineVersion": ran.version,
                    "stageName": ran.stage,
                    "actionName": ran.action,
                    "startTime": time(ran.start),
                    "lastUpdateTime": time(ran.update),
                    "status": ran.status,
                    "input": stored["input"].take(),
                    "output": stored["output"].take(),
                });
                if !ran.updated_by.is_empty() {
                    detail["updatedBy"] = ran.updated_by.as_str().into();
                }
                Ok(detail)
            })
            .collect::<Result<_>>()?;
        Ok(out)
    })?;
    reply(q, &out)
}
