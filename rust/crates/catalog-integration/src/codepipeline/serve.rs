//! Requests that change pipelines and their executions.
use super::{
    Result, broken,
    execution::detail,
    job::{Job, Scene, no_pipeline, pipeline, pipeline_arn},
    json::{list, text},
    source::Started,
    stored,
    work::Sources,
};
use rusqlite::{OptionalExtension, params};
use serde_json::{Value, json};
use std::{cell::RefCell, collections::BTreeMap, sync::Arc};
use tenka_sim_aws_catalog::{
    attach::{self, Input, fault, plain, reply},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{Fault, Raw},
    rds::clock,
    store::{
        Row,
        write::{exactly_one, update_row},
    },
    value::{Failure, stamp},
};

// Simulator bound of the earlier versions of one pipeline.
const KEPT_VERSIONS: i64 = 100;

/// The tags that AWS CloudFormation sets itself on a pipeline that a request
/// creates, as an extension of that request. A caller cannot state them.
#[derive(Clone)]
pub struct StackTags(pub BTreeMap<String, String>);

pub type Query<'a, 'c, 'e, 'p> = Lookup<'a, 'c, 'e, 'p>;

pub fn arn(q: &Query<'_, '_, '_, '_>, name: &str) -> String {
    pipeline_arn(&q.call.region, q.env.account, name)
}

/// The ARN that is recorded for the calling identity.
fn caller(q: &Query<'_, '_, '_, '_>) -> String {
    let principal = q.call.principal;
    if principal.starts_with("arn:") {
        principal.into()
    } else {
        format!("arn:aws:iam::{}:user/{principal}", q.env.account)
    }
}

/// Run a change of pipelines in one transaction of the request.
fn commit<T>(
    q: &mut Query<'_, '_, '_, '_>,
    change: impl FnOnce(&Job<'_, '_>) -> Result<T>,
) -> Result<T> {
    let request = q.call.request;
    let sources = request.extensions().get::<Arc<Sources>>().cloned();
    let sources = sources.unwrap_or_default();
    let now = clock(q.env.now);
    let entropy = RefCell::new(&mut *q.env.entropy);
    let scene = Scene {
        region: &q.call.region,
        account: q.env.account,
        now,
        random: &|bytes| entropy.borrow_mut().fill(bytes).is_ok(),
        platform: q.rds.platform.unwrap_or(&attach::Alone),
        extensions: request.extensions(),
        sources: &sources,
    };
    let tx = mutation::begin(request, q.db)?;
    scene.change(tx, |tx| mutation::commit(request, tx), change)
}

/// Run a change on a pipeline that was brought to rest at the time of the
/// request. The caller was authorized before.
pub fn with<T>(
    q: &mut Query<'_, '_, '_, '_>,
    name: &str,
    change: impl FnOnce(&Job<'_, '_>, &Row) -> Result<T>,
) -> Result<T> {
    commit(q, |job| job.with(name, |row| change(job, row)))
}

/// The dependent actions that the service authorization reference lists for
/// CreatePipeline and UpdatePipeline.
fn passes(q: &mut Query<'_, '_, '_, '_>, pipeline: &Value) -> Result<()> {
    q.auth.action("iam:PassRole", text(pipeline, "roleArn"))?;
    for stage in list(pipeline, "stages") {
        for action in list(stage, "actions") {
            let (verb, member) = match text(&action["actionTypeId"], "provider") {
                "CloudFormation" => ("iam:PassRole", "RoleArn"),
                "CodeStarSourceConnection" => {
                    ("codestar-connections:PassConnection", "ConnectionArn")
                }
                _ => continue,
            };
            let passed = text(&action["configuration"], member);
            if !passed.is_empty() {
                q.auth.action(verb, passed)?;
            }
        }
    }
    Ok(())
}

pub fn create(
    q: &mut Query<'_, '_, '_, '_>,
    request: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let pipeline = plain(q.input)?["pipeline"].take();
    let arn = arn(q, text(&pipeline, "name"));
    q.auth.authorize(&arn)?;
    passes(q, &pipeline)?;
    let mut input = q.input.clone();
    if let Some(StackTags(tags)) = q.call.request.extensions().get() {
        let own = tags.iter().map(|(key, value)| {
            Raw::Object(Fields::from([
                ("key".into(), Raw::String(key.clone())),
                ("value".into(), Raw::String(value.clone())),
            ]))
        });
        match input.entry("tags".into()).or_insert(Raw::Array(Vec::new())) {
            Raw::Array(tags) => tags.extend(own),
            _ => return Err(broken("the tags of a pipeline are a list")),
        }
    }
    let created = attach::create(q, &input, request, out)?;
    first(q, &pipeline);
    Ok(created)
}

/// Start a new pipeline that has a connection source, as AWS starts every new
/// pipeline. The pipeline exists by now, so a failure does not undo it.
fn first(q: &mut Query<'_, '_, '_, '_>, pipeline: &Value) {
    let connected = list(&pipeline["stages"][0], "actions")
        .iter()
        .any(|action| action["actionTypeId"]["provider"] == "CodeStarSourceConnection");
    if !connected {
        return;
    }
    let name = text(pipeline, "name");
    let caller = caller(q);
    let started = with(q, name, |job, row| {
        job.begin(
            row,
            &Started {
                kind: "CreatePipeline",
                detail: &caller,
                token: None,
                pins: json!({}),
            },
        )?;
        job.advance(row)
    });
    if let (Err(error), Some(sources)) =
        (started, q.call.request.extensions().get::<Arc<Sources>>())
    {
        sources.note(format!("A new pipeline did not start: {name}: {error:?}"));
    }
}

fn whole(row: &Row) -> Result<Value> {
    plain(&row.document)
}

pub fn get(q: &mut Query<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let input = plain(q.input)?;
    let arn = arn(q, text(&input, "name"));
    q.auth.authorize(&arn)?;
    let row = pipeline(q.db, &arn)?.ok_or_else(no_pipeline)?;
    let current = whole(&row)?;
    let metadata = json!({
        "pipelineArn": arn,
        "created": current["created"],
        "updated": current["updated"],
    });
    let wanted = input["version"].as_i64();
    let declaration = match wanted.filter(|&wanted| Some(wanted) != current["version"].as_i64()) {
        None => current,
        Some(wanted) => {
            let text: String = q
                .db
                .query_row(
                    "SELECT declaration FROM aws_codepipeline_versions WHERE pipeline=? AND version=?",
                    params![arn, wanted],
                    |row| row.get(0),
                )
                .optional()?
                .ok_or_else(|| {
                    fault(
                        "notfound",
                        "PipelineVersionNotFoundException",
                        "The pipeline has no stored version with this number.",
                    )
                })?;
            serde_json::from_str::<Value>(&text)
                .ok()
                .filter(Value::is_object)
                .ok_or_else(|| broken("invalid stored pipeline version"))?
        }
    };
    reply(q, &json!({"pipeline": declaration, "metadata": metadata}))
}

pub fn update(
    q: &mut Query<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let wanted = plain(q.input)?["pipeline"].take();
    let arn = arn(q, text(&wanted, "name"));
    q.auth.authorize(&arn)?;
    passes(q, &wanted)?;
    let Some(Raw::Object(mut next)) = q.input.get("pipeline").cloned() else {
        return Err(broken("a pipeline is an object"));
    };
    let next = commit(q, |job| {
        // UpdatePipeline models no exception for a missing pipeline.
        let mut row = pipeline(job.tx, &arn)?.ok_or_else(|| {
            Failure::from(Fault::invalid(
                "The pipeline does not exist in this Region.",
            ))
        })?;
        let version = whole(&row)?["version"]
            .as_i64()
            .filter(|version| *version > 0)
            .ok_or_else(|| broken("stored pipeline has no version"))?;
        // Resolve deadlines under the old declaration before the executions
        // that wait or are inside a stage are cancelled.
        job.advance(&row)?;
        exactly_one(job.tx.execute(
            "INSERT INTO aws_codepipeline_versions(pipeline,version,declaration) VALUES(?,?,?)",
            params![arn, version, stored(&whole(&row)?)?],
        ))?;
        job.tx.execute(
            "DELETE FROM aws_codepipeline_versions WHERE pipeline=? AND version<=?",
            params![arn, version - KEPT_VERSIONS],
        )?;
        next.entry("executionMode".into())
            .or_insert_with(|| Raw::String("SUPERSEDED".into()));
        next.insert("version".into(), Raw::Number((version + 1).to_string()));
        if let Some(created) = row.document.remove("created") {
            next.insert("created".into(), created);
        }
        next.insert("updated".into(), Raw::String(stamp::format(job.now)));
        row.document = next;
        update_row(job.tx, &row)?;
        // Waiting executions are cancelled now, one inside a stage once its
        // open approvals complete.
        job.tx.execute(
            "UPDATE aws_codepipeline_executions SET status='Cancelled',place='done',update_ms=? WHERE pipeline=? AND place='waiting'",
            params![job.millis(), arn],
        )?;
        job.tx.execute(
            "UPDATE aws_codepipeline_executions SET ending='cancel' WHERE pipeline=? AND place='stage' AND ending=''",
            [&arn],
        )?;
        job.prune(&arn)?;
        whole(&row)
    })?;
    reply(q, &json!({"pipeline": next}))
}

pub fn start(
    q: &mut Query<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = plain(q.input)?;
    let name = text(&input, "name");
    let arn = arn(q, name);
    q.auth.authorize(&arn)?;
    let caller = caller(q);
    let token = input["clientRequestToken"].as_str();
    let id = with(q, name, |job, row| {
        // A repeated request token names the execution that it started.
        if let Some(token) = token
            && let Some(id) = job.find::<String>(
                "SELECT id FROM aws_codepipeline_executions WHERE pipeline=? AND token=?",
                params![row.arn, token],
            )?
        {
            return Ok(id);
        }
        let id = job.begin(
            row,
            &Started {
                kind: "StartPipelineExecution",
                detail: &caller,
                token,
                pins: json!({}),
            },
        )?;
        job.advance(row)?;
        Ok(id)
    })?;
    reply(q, &json!({"pipelineExecutionId": id}))
}

pub fn stop(
    q: &mut Query<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = plain(q.input)?;
    let (name, id) = (
        text(&input, "pipelineName"),
        text(&input, "pipelineExecutionId"),
    );
    let arn = arn(q, name);
    q.auth.authorize(&arn)?;
    let abandon = input["abandon"] == true;
    let reason = input["reason"].as_str();
    with(q, name, |job, row| {
        // No exception is modeled for an execution that does not exist.
        let execution = job
            .execution(&row.arn, id)?
            .filter(|execution| execution.place != "done")
            .ok_or_else(|| {
                fault(
                    "conflict",
                    "PipelineExecutionNotStoppableException",
                    "The pipeline execution is not in progress in this pipeline.",
                )
            })?;
        if execution.status == "Stopping" && !abandon {
            return Err(fault(
                "conflict",
                "DuplicatedStopRequestException",
                "The pipeline execution is already in a Stopping state; it can only be abandoned.",
            )
            .into());
        }
        let (seq, now) = (execution.seq, job.millis());
        if execution.place == "waiting" {
            exactly_one(job.tx.execute(
                "UPDATE aws_codepipeline_executions SET status='Stopped',place='done',ending='stop',stop_reason=?,update_ms=? WHERE seq=?",
                params![reason, now, seq],
            ))?;
            return job.prune(&row.arn);
        }
        if abandon {
            job.tx.execute(
                "UPDATE aws_codepipeline_actions SET status='Abandoned',update_ms=? WHERE execution=? AND status='InProgress'",
                params![now, seq],
            )?;
        }
        exactly_one(job.tx.execute(
            "UPDATE aws_codepipeline_executions SET status='Stopping',ending='stop',stop_reason=coalesce(?,stop_reason),update_ms=? WHERE seq=?",
            params![reason, now, seq],
        ))?;
        exactly_one(job.tx.execute(
            "UPDATE aws_codepipeline_stage_runs SET status='Stopping' WHERE execution=? AND status IN ('InProgress','Stopping')",
            [seq],
        ))?;
        // With nothing in progress the execution is stopped at once, and the
        // stage takes the next one that waits.
        job.advance(row)
    })?;
    reply(q, &json!({"pipelineExecutionId": id}))
}

/// Why no open approval of the action has the token.
fn no_approval(declaration: &Value, stage: &str, action: &str) -> Failure {
    let named =
        |items: &'_ [Value], name: &str| items.iter().position(|item| text(item, "name") == name);
    let stages = list(declaration, "stages");
    let Some(place) = named(stages, stage) else {
        return fault(
            "notfound",
            "StageNotFoundException",
            "The pipeline has no stage with this name.",
        );
    };
    if named(list(&stages[place], "actions"), action).is_none() {
        return fault(
            "notfound",
            "ActionNotFoundException",
            "The stage has no action with this name.",
        );
    }
    fault(
        "conflict",
        "InvalidApprovalTokenException",
        "The token does not name an approval request of this action.",
    )
}

struct Approval {
    seq: i64,
    execution: i64,
    status: String,
    answered: bool,
    detail: String,
}

pub fn approve(
    q: &mut Query<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = plain(q.input)?;
    let (name, stage, action) = (
        text(&input, "pipelineName"),
        text(&input, "stageName"),
        text(&input, "actionName"),
    );
    let target = format!("{}/{stage}/{action}", arn(q, name));
    q.auth.authorize(&target)?;
    let summary = text(&input["result"], "summary");
    let approved = input["result"]["status"] == "Approved";
    let caller = caller(q);
    let at = with(q, name, |job, row| {
        let found = job
            .tx
            .query_row(
                "SELECT seq,execution,status,answered,detail FROM aws_codepipeline_actions WHERE pipeline=? AND stage=? AND action=? AND token=?",
                params![row.arn, stage, action, text(&input, "token")],
                |row| {
                    Ok(Approval {
                        seq: row.get(0)?,
                        execution: row.get(1)?,
                        status: row.get(2)?,
                        answered: row.get(3)?,
                        detail: row.get(4)?,
                    })
                },
            )
            .optional()?;
        let Some(approval) = found else {
            return Err(no_approval(&whole(row)?, stage, action).into());
        };
        if approval.status != "InProgress" {
            return Err(if approval.answered {
                fault(
                    "conflict",
                    "ApprovalAlreadyCompletedException",
                    "The approval action has already been approved or rejected.",
                )
            } else {
                fault(
                    "conflict",
                    "InvalidApprovalTokenException",
                    "The approval request has expired or was abandoned.",
                )
            }
            .into());
        }
        let mut detail = detail(&approval.detail)?;
        let mut outcome = json!({});
        if !approved {
            outcome["errorDetails"] =
                json!({"code": "JobFailed", "message": "The approval action was rejected."});
        }
        if !summary.is_empty() {
            outcome["externalExecutionSummary"] = summary.into();
        }
        detail["output"] = json!({"executionResult": outcome});
        exactly_one(job.tx.execute(
            "UPDATE aws_codepipeline_actions SET status=?,answered=1,summary=?,updated_by=?,update_ms=?,detail=? WHERE seq=? AND status='InProgress'",
            params![
                if approved { "Succeeded" } else { "Failed" },
                summary,
                caller,
                job.millis(),
                stored(&detail)?,
                approval.seq
            ],
        ))?;
        job.touch(approval.execution, job.millis())?;
        job.advance(row)?;
        Ok(stamp::format(job.now))
    })?;
    reply(q, &json!({"approvedAt": at}))
}
