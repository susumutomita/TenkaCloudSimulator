//! Bounded job metadata with ordered dependencies. Template action text is never stored or run.
use crate::{
    dispatch::Fields,
    generate::Generator,
    lookup::Lookup,
    mutation,
    raw::{self, Fault, Raw},
    references,
    store::{self, Error, Result},
    value::Canonical,
};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;

pub(crate) fn handles(model: &str, name: &str, spec: &Value) -> bool {
    model == "deadline"
        && matches!(
            name,
            "CreateJob"
                | "GetJob"
                | "ListJobs"
                | "UpdateJob"
                | "GetStep"
                | "ListSteps"
                | "UpdateStep"
                | "GetTask"
                | "ListTasks"
                | "UpdateTask"
        )
        && spec["Kind"] == "native"
        && spec["Name"] == name
        && spec["Handle"] == format!("deadline.{name}.handle")
        && spec.as_object().is_some_and(|m| m.len() == 3)
}

fn unsupported() -> Error {
    Fault {
        kind: "unimplemented".into(),
        message: "This request exceeds the supported job metadata subset.".into(),
    }
    .into()
}
fn missing() -> Error {
    Error::Modeled(
        Fault {
            kind: "missing".into(),
            message: "Deadline resource not found.".into(),
        },
        "ResourceNotFoundException",
    )
}
fn field<'a>(input: &'a Fields, k: &str) -> &'a str {
    match input.get(k) {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}
fn allowed(input: &Fields, keys: &[&str]) -> Result<()> {
    if input.keys().any(|s| !keys.contains(&s.as_str())) {
        return Err(unsupported());
    }
    Ok(())
}
mod template;
const SCHEMA: &str = "CREATE TABLE IF NOT EXISTS aws_deadline_metadata(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, farm TEXT NOT NULL,
 queue TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 id TEXT NOT NULL, created INTEGER NOT NULL, token TEXT NOT NULL,
 fingerprint TEXT NOT NULL, document TEXT NOT NULL, UNIQUE(queue,id));
 CREATE UNIQUE INDEX IF NOT EXISTS aws_deadline_metadata_token
 ON aws_deadline_metadata(queue,token) WHERE token<>'';
 CREATE INDEX IF NOT EXISTS aws_deadline_metadata_farm ON aws_deadline_metadata(farm);
 CREATE INDEX IF NOT EXISTS aws_deadline_metadata_region ON aws_deadline_metadata(region,created);";

fn issue(q: &mut Lookup<'_, '_, '_, '_>, format: &str) -> Result<String> {
    Generator::parse(format)
        .and_then(|g| g.issue("", q.env.entropy))
        .map_err(|_| Error::Invalid("Deadline identifier"))
}

struct Scope {
    farm: String,
    queue: String,
    id: String,
    ms: i64,
    stamp: String,
}
impl Scope {
    fn cutoff(&self) -> i64 {
        self.ms - 120 * 86400000
    }
    fn create(
        &self,
        tx: &Transaction<'_>,
        q: &mut Lookup<'_, '_, '_, '_>,
        input: &BTreeMap<String, Canonical>,
    ) -> Result<Value> {
        let plan = template::parse(q.input)?;
        tx.execute(
            "DELETE FROM aws_deadline_metadata WHERE region=? AND created<=?",
            params![q.call.region, self.cutoff()],
        )?;
        let token = field(q.input, "clientToken");
        let digest = store::fingerprint(input, &["clientToken"])?;
        if !token.is_empty()
            && let Some((id, previous)) = tx
                .query_row(
                    "SELECT id,fingerprint FROM aws_deadline_metadata WHERE queue=? AND token=?",
                    params![self.queue, token],
                    |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)),
                )
                .optional()?
        {
            if previous != digest {
                return Err(
                    Fault::invalid("The client token belongs to a different job request.").into(),
                );
            }
            return Ok(json!({"jobId":id}));
        }
        // Legacy rows own one task.
        let full: bool = tx.query_row(
            "SELECT (SELECT count(*) FROM aws_deadline_metadata WHERE farm=?1)>=100000
                OR (SELECT COALESCE(sum(COALESCE(json_extract(document,'$.total'),1)),0) FROM aws_deadline_metadata WHERE region=?2)+?3>200000",
            params![self.farm, q.call.region, i64::try_from(plan.total).map_err(|_| Error::Invalid("Deadline task count"))?],
            |r| r.get(0),
        )?;
        if full {
            return Err(Error::Modeled(
                Fault::invalid("Deadline metadata quota exceeded."),
                "ServiceQuotaExceededException",
            ));
        }
        let Some(Canonical::Integer(priority)) = input.get("priority") else {
            return Err(unsupported());
        };
        let mut job = json!({
            "jobId": self.id, "name": plan.title, "priority": priority,
            "maxWorkerCount": -1, "lifecycleStatusMessage": "",
            "createdAt": self.stamp, "createdBy": q.call.principal
        });
        if !plan.parameters.is_empty() {
            job["parameters"] = json!(plan.parameters);
        }
        let mut steps = Vec::new();
        for item in plan.steps {
            let id = issue(q, "hex:32:step-")?;
            let mut info = json!({"stepId":id,"name":item.label,"createdAt":self.stamp,"createdBy":q.call.principal});
            let status = if item.parents.is_empty() {
                "READY"
            } else {
                "PENDING"
            };
            let make = |i: usize| {
                json!({
                    "taskId": format!("task-{}-{i}",&id[5..]), "failureRetryCount": 0,
                    "runStatus": status, "createdAt":self.stamp, "createdBy":q.call.principal
                })
            };
            let tasks = if let Some((name, range)) = item.range {
                info["parameterSpace"] = json!({"parameters":[{"name":name,"type":"INT"}]});
                range
                    .enumerate()
                    .map(|(i, n)| {
                        let mut v = make(i);
                        v["parameters"][&name] = json!({"int":n.to_string()});
                        v
                    })
                    .collect()
            } else {
                vec![make(0)]
            };
            steps.push(Step {
                info,
                tasks,
                parents: item.parents,
            });
        }
        let state = State {
            job,
            steps,
            total: plan.total,
        };
        tx.execute(
            "INSERT INTO aws_deadline_metadata(region,farm,queue,id,created,token,fingerprint,document)
             VALUES(?,?,?,?,?,?,?,?)",
            params![q.call.region,self.farm,self.queue,self.id,self.ms,token,digest,serde_json::to_string(&state).map_err(|_|Error::Invalid("Deadline metadata"))?],
        )?;
        Ok(json!({"jobId":self.id}))
    }
    fn list(&self, tx: &Transaction<'_>, fields: &Fields) -> Result<Value> {
        allowed(fields, &["farmId", "queueId", "maxResults"])?;
        let max = match fields.get("maxResults") {
            Some(Raw::Number(s)) => s.parse::<u16>().map_err(|_| unsupported())?.min(100),
            None => 100,
            _ => return Err(unsupported()),
        };
        let mut stmt = tx.prepare(
            "SELECT document FROM aws_deadline_metadata
             WHERE queue=? AND created>? ORDER BY seq LIMIT ?",
        )?;
        let rows = stmt.query_map(params![self.queue, self.cutoff(), max + 1], |r| {
            r.get::<_, String>(0)
        })?;
        let mut jobs = Vec::new();
        for row in rows {
            if jobs.len() == usize::from(max) {
                return Err(unsupported());
            }
            let mut summary = decode(&row?)?.job_view();
            if let Some(fields) = summary.as_object_mut() {
                fields.remove("parameters");
            }
            jobs.push(summary);
        }
        Ok(json!({"jobs":jobs}))
    }
}
#[derive(serde::Serialize, serde::Deserialize)]
struct State {
    job: Value,
    steps: Vec<Step>,
    total: usize,
}
#[derive(serde::Serialize, serde::Deserialize)]
struct Step {
    info: Value,
    parents: Vec<usize>,
    tasks: Vec<Value>,
}

fn decode(data: &str) -> Result<State> {
    let invalid = || Error::Invalid("Deadline metadata");
    if let Ok(state) = serde_json::from_str::<State>(data) {
        if state.steps.is_empty()
            || state.steps.iter().enumerate().any(|(i, step)| {
                step.tasks.is_empty() || step.parents.iter().any(|&parent| parent >= i)
            })
        {
            return Err(invalid());
        }
        return Ok(state);
    }
    // First-generation documents contained a single step and task.
    let mut old: Value = serde_json::from_str(data).map_err(|_| invalid())?;
    if !["job", "step", "task"].iter().all(|k| old[k].is_object()) {
        return Err(invalid());
    }
    Ok(State {
        job: old["job"].take(),
        steps: vec![Step {
            info: old["step"].take(),
            parents: vec![],
            tasks: vec![old["task"].take()],
        }],
        total: 1,
    })
}

fn aggregate<'a>(out: &mut Value, tasks: impl Iterator<Item = &'a Value>) {
    let mut counts = json!({});
    for s in [
        "PENDING",
        "READY",
        "ASSIGNED",
        "STARTING",
        "SCHEDULED",
        "INTERRUPTING",
        "RUNNING",
        "SUSPENDED",
        "CANCELED",
        "FAILED",
        "SUCCEEDED",
        "NOT_COMPATIBLE",
    ] {
        counts[s] = json!(0);
    }
    for task in tasks {
        let s = task["runStatus"].as_str().unwrap_or_default();
        counts[s] = json!(counts[s].as_u64().unwrap_or_default() + 1);
    }
    out["taskRunStatus"] = json!(
        ["READY", "PENDING", "SUSPENDED", "FAILED", "CANCELED"]
            .into_iter()
            .find(|s| counts[*s] != 0)
            .unwrap_or("SUCCEEDED")
    );
    out["taskRunStatusCounts"] = counts;
    out["taskFailureRetryCount"] = json!(0);
    if out["lifecycleStatus"].is_null() {
        out["lifecycleStatus"] = json!("CREATE_COMPLETE");
    }
}
impl State {
    fn job_view(&self) -> Value {
        let mut v = self.job.clone();
        aggregate(&mut v, self.steps.iter().flat_map(|s| &s.tasks));
        v
    }
    fn statuses(&self) -> Vec<Value> {
        self.steps
            .iter()
            .map(|s| {
                let mut v = json!({});
                aggregate(&mut v, s.tasks.iter());
                v["taskRunStatus"].take()
            })
            .collect()
    }
    fn step_views(&self) -> Vec<Value> {
        let statuses = self.statuses();
        self.steps
            .iter()
            .enumerate()
            .map(|(i, step)| {
                let mut view = step.info.clone();
                aggregate(&mut view, step.tasks.iter());
                let resolved = step
                    .parents
                    .iter()
                    .filter(|&&p| statuses[p] == "SUCCEEDED")
                    .count();
                let consumers = self
                    .steps
                    .iter()
                    .filter(|other| other.parents.contains(&i))
                    .count();
                let done = if statuses[i] == "SUCCEEDED" {
                    consumers
                } else {
                    0
                };
                view["dependencyCounts"] = json!({
                    "dependenciesResolved": resolved,
                    "dependenciesUnresolved": step.parents.len()-resolved,
                    "consumersResolved": done,
                    "consumersUnresolved": consumers-done
                });
                view
            })
            .collect()
    }
    fn propagate(&mut self, previous: &[Value], reset: Option<usize>, requeue: bool) {
        // Parents precede children, so each transition is visible to all consumers.
        let mut statuses = Vec::<Value>::new();
        for (i, step) in self.steps.iter_mut().enumerate() {
            let ready = step.parents.iter().all(|&p| statuses[p] == "SUCCEEDED");
            let dead = step.parents.iter().any(|&p| {
                statuses[p] != previous[p] && (statuses[p] == "FAILED" || statuses[p] == "CANCELED")
            });
            for task in &mut step.tasks {
                let status = &mut task["runStatus"];
                if dead && (*status == "PENDING" || *status == "READY" || *status == "SUSPENDED") {
                    *status = json!("CANCELED");
                } else if !step.parents.is_empty() && ready && *status == "PENDING" {
                    *status = json!("READY");
                } else if !ready && requeue && reset.is_none_or(|n| n == i) && *status == "READY" {
                    *status = json!("PENDING");
                }
            }
            let mut view = json!({});
            aggregate(&mut view, step.tasks.iter());
            statuses.push(view["taskRunStatus"].take());
        }
    }
}

fn status_conflict(message: &str) -> Error {
    Error::Modeled(
        Fault {
            kind: "conflict".into(),
            message: message.into(),
        },
        "ConflictException",
    )
}

// A state conflict concerns the enclosing job even when a step or task was addressed.
fn job_failure(error: Error, id: &str) -> references::Error {
    match error {
        Error::Modeled(fault, "ResourceNotFoundException") if fault.kind == "notfound" => {
            crate::value::Failure {
                fault,
                code: Some("ResourceNotFoundException".into()),
                fields: Fields::from([
                    ("resourceType".into(), Raw::String("job".into())),
                    ("resourceId".into(), Raw::String(id.into())),
                ]),
            }
            .into()
        }
        Error::Modeled(fault, "ConflictException") if fault.kind == "conflict" => {
            crate::value::Failure {
                fault,
                code: Some("ConflictException".into()),
                fields: Fields::from([
                    ("reason".into(), Raw::String("STATUS_CONFLICT".into())),
                    ("resourceType".into(), Raw::String("job".into())),
                    ("resourceId".into(), Raw::String(id.into())),
                ]),
            }
            .into()
        }
        other => other.into(),
    }
}

fn change(
    state: &mut State,
    step: Option<usize>,
    task: Option<usize>,
    input: &Fields,
    stamp: &str,
    actor: &str,
) -> Result<()> {
    let target = if task.is_some() {
        "targetRunStatus"
    } else {
        "targetTaskRunStatus"
    };
    let mut keys = vec!["farmId", "queueId", "jobId", "clientToken", target];
    if step.is_none() {
        keys.extend(["priority", "lifecycleStatus"]);
    } else {
        keys.push("stepId");
    }
    if task.is_some() {
        keys.push("taskId");
    }
    allowed(input, &keys)?;
    if state.job["lifecycleStatus"] == "ARCHIVED" {
        return Err(status_conflict(
            "An archived job can't be scheduled or modified.",
        ));
    }
    let status = field(input, target);
    let archive = field(input, "lifecycleStatus") == "ARCHIVED";
    if (input.contains_key("lifecycleStatus") && !archive)
        || (status.is_empty() && !input.contains_key("priority") && !archive)
    {
        return Err(unsupported());
    }
    if let Some(Raw::Number(n)) = input.get("priority") {
        state.job["priority"] = json!(n.parse::<i64>().map_err(|_| unsupported())?);
    }
    let touch = |v: &mut Value| {
        v["updatedAt"] = json!(stamp);
        v["updatedBy"] = json!(actor);
    };
    if !status.is_empty() {
        if !matches!(
            status,
            "READY" | "SUSPENDED" | "CANCELED" | "FAILED" | "SUCCEEDED" | "PENDING"
        ) {
            return Err(unsupported());
        }
        let before = state.statuses();
        for (i, s) in state.steps.iter_mut().enumerate() {
            if step.is_some_and(|j| j != i) {
                continue;
            }
            for (n, t) in s.tasks.iter_mut().enumerate() {
                if task.is_some_and(|j| j != n) {
                    continue;
                }
                let old = t["runStatus"].as_str().unwrap_or_default();
                let next = if task.is_some() {
                    status
                } else {
                    match status {
                        "READY" | "PENDING" => "READY",
                        "FAILED" if old == "SUCCEEDED" => continue,
                        "CANCELED" if matches!(old, "SUCCEEDED" | "FAILED") => continue,
                        "SUSPENDED" if matches!(old, "SUCCEEDED" | "FAILED" | "CANCELED") => {
                            continue;
                        }
                        _ => status,
                    }
                };
                t["runStatus"] = json!(next);
                touch(t);
            }
        }
        state.propagate(
            &before,
            step,
            task.is_none() && matches!(status, "READY" | "PENDING"),
        );
    }
    if archive {
        if !matches!(
            state.job_view()["taskRunStatus"].as_str(),
            Some("FAILED" | "CANCELED" | "SUSPENDED" | "SUCCEEDED" | "NOT_COMPATIBLE")
        ) {
            return Err(status_conflict(
                "Only a job in the FAILED, CANCELED, SUCCEEDED, SUSPENDED or NOT_COMPATIBLE state can be archived.",
            ));
        }
        state.job["lifecycleStatus"] = json!("ARCHIVED");
    }
    let item = match (step, task) {
        (Some(i), Some(n)) => &mut state.steps[i].tasks[n],
        (Some(i), None) => &mut state.steps[i].info,
        _ => &mut state.job,
    };
    if !status.is_empty() {
        item[target] = json!(status);
    }
    touch(item);
    Ok(())
}
pub(crate) fn run(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &BTreeMap<String, Canonical>,
) -> references::Result<Fields> {
    let op = q.call.name;
    let farm = format!(
        "arn:aws:deadline:{}:{}:farm/{}",
        q.call.region,
        q.env.account,
        field(q.input, "farmId")
    );
    let queue = format!("{farm}/queue/{}", field(q.input, "queueId"));
    let id = match op {
        "CreateJob" => issue(q, "hex:32:job-")?,
        "ListJobs" => "*".into(),
        _ => field(q.input, "jobId").to_owned(),
    };
    q.auth.authorize(&format!("{queue}/job/{id}"))?;
    let ms = i64::try_from(q.env.now.unix_timestamp_nanos() / 1_000_000)
        .map_err(|_| Error::Invalid("Deadline clock"))?;
    let stamp = Canonical::Timestamp(
        q.env
            .now
            .replace_millisecond(q.env.now.millisecond())
            .map_err(|_| Error::Invalid("Deadline clock"))?,
    )
    .stored()
    .map_err(Error::from)?;
    let Raw::String(stamp) = stamp else {
        return Err(Error::Invalid("Deadline timestamp").into());
    };
    let scope = Scope {
        farm,
        queue,
        id,
        ms,
        stamp,
    };
    let tx = mutation::begin(q.call.request, q.db)?;
    let result = execute(&tx, &scope, q, input).map_err(|e| job_failure(e, &scope.id))?;
    let out = raw::json_object(result.to_string().as_bytes()).map_err(Error::from)?;
    mutation::commit(q.call.request, tx)?;
    Ok(out)
}

fn execute(
    tx: &Transaction<'_>,
    s: &Scope,
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &BTreeMap<String, Canonical>,
) -> Result<Value> {
    let op = q.call.name;
    if !tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources
            WHERE service='deadline' AND kind='queue' AND arn=? AND region=?)",
        params![s.queue, q.call.region],
        |r| r.get::<_, bool>(0),
    )? {
        return Err(missing());
    }
    // Only a missing job under an existing queue identifies the requested job.
    let absent_job = || {
        if op == "GetJob" {
            Error::Modeled(
                Fault {
                    kind: "notfound".into(),
                    message: format!("The job {} does not exist.", s.id),
                },
                "ResourceNotFoundException",
            )
        } else {
            missing()
        }
    };
    if op=="CreateJob" {
        tx.execute_batch(SCHEMA)?;
    } else if !tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='aws_deadline_metadata')",
        [],
        |r| r.get::<_,bool>(0),
    )? {
        if op=="ListJobs" {
            allowed(q.input,&["farmId","queueId","maxResults"])?;
            return Ok(json!({"jobs":[]}));
        }
        return Err(absent_job());
    }
    match op {
        "CreateJob" => return s.create(tx, q, input),
        "ListJobs" => return s.list(tx, q.input),
        _ => {}
    }
    let data = tx
        .query_row(
            "SELECT document FROM aws_deadline_metadata WHERE queue=? AND id=? AND created>?",
            params![s.queue, s.id, s.cutoff()],
            |r| r.get::<_, String>(0),
        )
        .optional()?
        .ok_or_else(absent_job)?;
    let mut state = decode(&data)?;
    let step = if matches!(op, "UpdateJob" | "GetJob" | "ListSteps") {
        None
    } else {
        Some(
            state
                .steps
                .iter()
                .position(|s| s.info["stepId"] == field(q.input, "stepId"))
                .ok_or_else(missing)?,
        )
    };
    let task = if matches!(op, "GetTask" | "UpdateTask") {
        Some(
            state.steps[step.ok_or_else(missing)?]
                .tasks
                .iter()
                .position(|t| t["taskId"] == field(q.input, "taskId"))
                .ok_or_else(missing)?,
        )
    } else {
        None
    };
    if op.starts_with("Update") {
        change(&mut state, step, task, q.input, &s.stamp, q.call.principal)?;
        store::write::exactly_one(tx.execute(
            "UPDATE aws_deadline_metadata SET document=? WHERE queue=? AND id=?",
            params![
                serde_json::to_string(&state).map_err(|_| Error::Invalid("Deadline metadata"))?,
                s.queue,
                s.id
            ],
        ))?;
        return Ok(json!({}));
    }
    match (op, step, task) {
        ("GetJob", _, _) => Ok(state.job_view()),
        ("GetStep", Some(i), _) => Ok(state.step_views().swap_remove(i)),
        ("GetTask", Some(i), Some(n)) => Ok(state.steps[i].tasks.swap_remove(n)),
        ("ListSteps" | "ListTasks", _, _) => {
            let mut keys = vec!["farmId", "queueId", "jobId", "maxResults"];
            if step.is_some() {
                keys.push("stepId");
            }
            allowed(q.input, &keys)?;
            let (key, items) = match step {
                Some(i) => ("tasks", std::mem::take(&mut state.steps[i].tasks)),
                None => {
                    let mut steps = state.step_views();
                    for step in &mut steps {
                        if let Some(fields) = step.as_object_mut() {
                            fields.remove("parameterSpace");
                        }
                    }
                    ("steps", steps)
                }
            };
            let limit = match q.input.get("maxResults") {
                Some(Raw::Number(n)) => n.parse::<usize>().map_err(|_| unsupported())?.min(100),
                None => 100,
                _ => return Err(unsupported()),
            };
            if items.len() > limit {
                return Err(unsupported());
            }
            Ok(json!({(key):items}))
        }
        _ => Err(unsupported()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn legacy_document_preserves_identity_and_status() {
        let mut state=decode(r#"{"job":{"jobId":"j"},"step":{"stepId":"s"},"task":{"taskId":"t","runStatus":"SUSPENDED"}}"#).unwrap();
        assert_eq!(state.job_view()["taskRunStatusCounts"]["SUSPENDED"], 1);
        change(
            &mut state,
            None,
            None,
            &Fields::from([("targetTaskRunStatus".into(), Raw::String("READY".into()))]),
            "now",
            "actor",
        )
        .unwrap();
        let restored = decode(&serde_json::to_string(&state).unwrap()).unwrap();
        assert_eq!(restored.steps[0].tasks[0]["taskId"], "t");
        assert_eq!(restored.step_views()[0]["taskRunStatus"], "READY");
    }
    #[test]
    fn status_conflict_identifies_the_job() {
        let references::Error::Modeled(failure) =
            job_failure(status_conflict("not writable"), "job-example")
        else {
            panic!("expected a modeled conflict")
        };
        assert_eq!(failure.code.as_deref(), Some("ConflictException"));
        assert_eq!(field(&failure.fields, "reason"), "STATUS_CONFLICT");
        assert_eq!(field(&failure.fields, "resourceType"), "job");
        assert_eq!(field(&failure.fields, "resourceId"), "job-example");
    }
    #[test]
    fn dependency_and_archive_transitions() {
        let mut state = State {
            job: json!({}),
            steps: vec![
                Step {
                    info: json!({}),
                    tasks: vec![json!({"runStatus":"READY"}); 3],
                    parents: vec![],
                },
                Step {
                    info: json!({}),
                    tasks: vec![json!({"runStatus":"PENDING"})],
                    parents: vec![0],
                },
            ],
            total: 4,
        };
        let update = |state: &mut State, i, t, key: &str, value: &str| {
            change(
                state,
                i,
                t,
                &Fields::from([(key.into(), Raw::String(value.into()))]),
                "now",
                "actor",
            )
        };
        assert!(update(&mut state, None, None, "lifecycleStatus", "ARCHIVED").is_err());
        // Explicitly pending independent tasks are not waiting for a parent.
        update(&mut state, Some(0), Some(0), "targetRunStatus", "PENDING").unwrap();
        assert_eq!(state.steps[0].tasks[0]["runStatus"], "PENDING");
        assert_eq!(state.steps[0].tasks[0]["targetRunStatus"], "PENDING");
        assert_eq!(state.job_view()["taskRunStatusCounts"]["PENDING"], 2);
        update(&mut state, Some(0), Some(0), "targetRunStatus", "FAILED").unwrap();
        assert_eq!(state.step_views()[1]["taskRunStatus"], "PENDING");
        update(
            &mut state,
            Some(0),
            None,
            "targetTaskRunStatus",
            "SUCCEEDED",
        )
        .unwrap();
        assert_eq!(state.step_views()[1]["taskRunStatus"], "READY");
        update(&mut state, None, None, "targetTaskRunStatus", "CANCELED").unwrap();
        assert_eq!(state.job_view()["taskRunStatusCounts"]["SUCCEEDED"], 3);
        update(&mut state, None, None, "lifecycleStatus", "ARCHIVED").unwrap();
        let mut restored = decode(&serde_json::to_string(&state).unwrap()).unwrap();
        assert!(update(&mut restored, None, None, "targetTaskRunStatus", "READY").is_err());
        assert_eq!(restored.job_view()["lifecycleStatus"], "ARCHIVED");
    }
}
