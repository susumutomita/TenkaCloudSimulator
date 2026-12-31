//! One independent task per job. Template action text is never stored or run.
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
        message: "This request exceeds the supported single-step job metadata subset.".into(),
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
        let (job, step) = template::parse(q.input)?;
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
        // Each stored job owns exactly one task.
        let full: bool = tx.query_row(
            "SELECT (SELECT count(*) FROM aws_deadline_metadata WHERE farm=?1)>=100000
                OR (SELECT count(*) FROM aws_deadline_metadata WHERE region=?2)>=200000",
            params![self.farm, q.call.region],
            |r| r.get(0),
        )?;
        if full {
            return Err(Error::Modeled(
                Fault::invalid("Deadline metadata quota exceeded."),
                "ServiceQuotaExceededException",
            ));
        }
        let step_id = issue(q, "hex:32:step-")?;
        let task_id = format!("task-{}-0", &step_id[5..]);
        let Some(Canonical::Integer(priority)) = input.get("priority") else {
            return Err(unsupported());
        };
        let mut state = json!({
            "job":{"jobId":self.id,"name":job,"priority":priority,"maxWorkerCount":-1,"lifecycleStatusMessage":""},
            "step":{"stepId":step_id,"name":step,"dependencyCounts":{"consumersResolved":0,"consumersUnresolved":0,"dependenciesResolved":0,"dependenciesUnresolved":0}},
            "task":{"taskId":task_id,"failureRetryCount":0,"runStatus":"READY"}
        });
        for key in ["job", "step", "task"] {
            state[key]["createdAt"] = json!(self.stamp);
            state[key]["createdBy"] = json!(q.call.principal);
        }
        tx.execute(
            "INSERT INTO aws_deadline_metadata(region,farm,queue,id,created,token,fingerprint,document)
             VALUES(?,?,?,?,?,?,?,?)",
            params![q.call.region,self.farm,self.queue,self.id,self.ms,token,digest,state.to_string()],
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
            jobs.push(view(&decode(&row?)?, "job"));
        }
        Ok(json!({"jobs":jobs}))
    }
}
fn decode(data: &str) -> Result<Value> {
    serde_json::from_str(data).map_err(|_| Error::Invalid("Deadline metadata"))
}
fn view(state: &Value, key: &str) -> Value {
    let mut v = state[key].clone();
    if key != "task" {
        let status = &state["task"]["runStatus"];
        v["lifecycleStatus"] = json!("CREATE_COMPLETE");
        v["taskFailureRetryCount"] = json!(0);
        v["taskRunStatus"] = status.clone();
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
            v["taskRunStatusCounts"][s] = json!(i32::from(status == s));
        }
    }
    v
}

fn change(state: &mut Value, key: &str, q: &Lookup<'_, '_, '_, '_>, stamp: &str) -> Result<()> {
    let target = if key == "task" {
        "targetRunStatus"
    } else {
        "targetTaskRunStatus"
    };
    let mut keys = vec!["farmId", "queueId", "jobId", "clientToken", target];
    if key == "job" {
        keys.push("priority");
    } else {
        keys.push("stepId");
    }
    if key == "task" {
        keys.push("taskId");
    }
    allowed(q.input, &keys)?;
    let status = field(q.input, target);
    if status.is_empty() && !q.input.contains_key("priority") {
        return Err(unsupported());
    }
    if let Some(Raw::Number(n)) = q.input.get("priority") {
        state["job"]["priority"] = json!(n.parse::<i64>().map_err(|_| unsupported())?);
    }
    if !status.is_empty() {
        if !matches!(status, "READY" | "SUSPENDED") {
            return Err(unsupported());
        }
        state[key][target] = json!(status);
        state["task"]["runStatus"] = json!(status);
        state["task"]["updatedAt"] = json!(stamp);
        state["task"]["updatedBy"] = json!(q.call.principal);
    }
    state[key]["updatedAt"] = json!(stamp);
    state[key]["updatedBy"] = json!(q.call.principal);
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
    let result = execute(&tx, &scope, q, input)?;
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
        return Err(missing());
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
        .ok_or_else(missing)?;
    let mut state = decode(&data)?;
    let key = match op {
        "UpdateJob" | "GetJob" => "job",
        "GetStep" | "ListSteps" | "UpdateStep" => "step",
        "ListTasks" | "GetTask" | "UpdateTask" => "task",
        _ => return Err(unsupported()),
    };
    if (key == "task" || (key == "step" && op != "ListSteps"))
        && state["step"]["stepId"] != field(q.input, "stepId")
    {
        return Err(missing());
    }
    if key == "task" && op != "ListTasks" && state["task"]["taskId"] != field(q.input, "taskId") {
        return Err(missing());
    }
    if op.starts_with("Update") {
        change(&mut state, key, q, &s.stamp)?;
        store::write::exactly_one(tx.execute(
            "UPDATE aws_deadline_metadata SET document=? WHERE queue=? AND id=?",
            params![state.to_string(), s.queue, s.id],
        ))?;
        return Ok(json!({}));
    }
    let item = view(&state, key);
    if op == "ListSteps" || op == "ListTasks" {
        let mut keys = vec!["farmId", "queueId", "jobId", "maxResults"];
        if key == "task" {
            keys.push("stepId");
        }
        allowed(q.input, &keys)?;
        return Ok(json!({format!("{key}s"):[item]}));
    }
    Ok(item)
}
