//! The tasks of a queue.
use super::{
    Asked,
    queues::{Queue, end_tasks},
    rules,
};
use crate::PROJECT;
use crate::delivery::{Bytes, Routing, Span, Status, TARGET, Target, members, message, route};
use crate::front::{
    Fault, Result, empty, exhausted, exists, missing, page, parameter, precondition, wrong,
};
use crate::message::{Fields, Kind, decode, enumeration};
use crate::{moment, rest::go_json};
use rusqlite::{OptionalExtension, Row, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value, json};

const WHY: &str = "a task of the simulator has a name, appEngineHttpRequest, scheduleTime and dispatchDeadline. It is sent only to the App Engine application of the project.";
/// The names of Task.View in the order of their numbers.
const VIEWS: &[&str] = &["VIEW_UNSPECIFIED", "BASIC", "FULL"];
const MOST_PAGE: usize = 100;

/// A client may send back what it read, so the output only members are known.
const TASK: Fields = &[
    ("name", Kind::Text),
    ("appEngineHttpRequest", Kind::Object(TARGET)),
    ("scheduleTime", Kind::Time),
    ("dispatchDeadline", Kind::Duration),
    ("createTime", Kind::Any),
    ("dispatchCount", Kind::Any),
    ("responseCount", Kind::Any),
    ("firstAttempt", Kind::Any),
    ("lastAttempt", Kind::Any),
    ("view", Kind::Any),
];
const CREATE: Fields = &[("task", Kind::Object(TASK)), ("responseView", Kind::Any)];
const RUN: Fields = &[("responseView", Kind::Any)];

#[derive(Deserialize, Default)]
#[serde(rename_all = "camelCase", default)]
struct Given {
    name: String,
    app_engine_http_request: Option<Target>,
    schedule_time: Option<String>,
    dispatch_deadline: Option<Span>,
}

/// What a stored task sends. Its body is stored apart.
#[derive(Serialize, Deserialize)]
pub struct Spec {
    #[serde(default)]
    pub request: Target,
    #[serde(default = "no_deadline")]
    deadline: Span,
}
fn no_deadline() -> Span {
    Span(0)
}

/// An Attempt of a task.
#[derive(Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct Attempt {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub schedule_time: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub dispatch_time: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub response_time: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub response_status: Option<Status>,
}

pub struct Task {
    pub seq: i64,
    pub id: String,
    created: i64,
    pub due: i64,
    pub first: i64,
    pub dispatches: i64,
    pub responses: i64,
    /// The HTTP status of the last response.
    pub previous: i64,
    pub last: Attempt,
    pub spec: Spec,
}

pub const COLUMNS: &str = "SELECT seq,id,created,due,first,dispatches,responses,previous,last,spec,body FROM gcp_cloudtasks_tasks WHERE ";

/// A stored task, or why it cannot be read.
pub fn read(row: &Row<'_>) -> rusqlite::Result<std::result::Result<Task, String>> {
    let id: String = row.get(1)?;
    let (last, spec): (String, String) = (row.get(8)?, row.get(9)?);
    let (Ok(last), Ok(mut spec)) = (
        serde_json::from_str(&last),
        serde_json::from_str::<Spec>(&spec),
    ) else {
        return Ok(Err(format!("the stored task {id} is damaged")));
    };
    spec.request.body = Bytes(row.get(10)?);
    Ok(Ok(Task {
        seq: row.get(0)?,
        id,
        created: row.get(2)?,
        due: row.get(3)?,
        first: row.get(4)?,
        dispatches: row.get(5)?,
        responses: row.get(6)?,
        previous: row.get(7)?,
        last,
        spec,
    }))
}

impl Queue {
    /// The routing of a task: that of the queue overrides its own.
    pub fn routed<'a>(&'a self, task: &'a Task) -> Option<&'a Routing> {
        let own = self.spec.app_engine_routing_override.as_ref();
        own.or(task.spec.request.app_engine_routing.as_ref())
    }

    /// A task as a caller sees it, with the routing that its next attempt uses.
    fn task_reply(&self, tx: &Transaction<'_>, task: &Task, view: &str) -> Result<Value> {
        let is_full = view == "FULL";
        let mut request = members(&task.spec.request)?;
        if !is_full {
            request.remove("body");
        }
        let routing = route(tx, self.routed(task))?.routing;
        request.insert("appEngineRouting".into(), json!(routing));
        let mut reply = json!({
            "name": format!("{}/tasks/{}", self.name(), task.id),
            "view": if is_full { "FULL" } else { "BASIC" },
            "appEngineHttpRequest": request,
            "createTime": moment::stamp_ms(task.created - task.created.rem_euclid(1000)),
            "scheduleTime": moment::stamp_ms(task.due),
            "dispatchDeadline": task.spec.deadline,
        });
        if task.dispatches > 0 {
            reply["dispatchCount"] = task.dispatches.into();
            reply["firstAttempt"] = json!({"dispatchTime": moment::stamp_ms(task.first)});
            reply["lastAttempt"] = json!(task.last);
        }
        if task.responses > 0 {
            reply["responseCount"] = task.responses.into();
        }
        Ok(reply)
    }
}

/// The view that a query asks for by its name or its number.
fn view(text: &str) -> Result<&'static str> {
    let given = match text.parse::<u32>() {
        _ if text.is_empty() => None,
        Ok(number) if !text.starts_with('+') => Some(number.into()),
        _ => Some(text.into()),
    };
    Ok(enumeration(given.as_ref(), "responseView", VIEWS)?)
}

fn view_in(given: &Map<String, Value>, message: &str) -> Result<&'static str> {
    let member = format!("{message}.responseView");
    Ok(enumeration(given.get("responseView"), &member, VIEWS)?)
}

impl Asked<'_> {
    pub fn create_task(&self) -> Result<Value> {
        let mut given = decode(self.call.body, "CreateTaskRequest", WHY, CREATE)?;
        let Some(Value::Object(task)) = given.remove("task") else {
            return Err(wrong("CreateTaskRequest.task is required."));
        };
        let view = view_in(&given, "CreateTaskRequest")?;
        let task: Given = message(task)?;
        let mut request = task
            .app_engine_http_request
            .ok_or_else(|| wrong("Task.appEngineHttpRequest is required."))?;
        request.check("Task.appEngineHttpRequest")?;
        if request.relative_uri.contains('#') {
            return Err(wrong(
                "Task.appEngineHttpRequest.relativeUri must not have a fragment.",
            ));
        }
        let deadline = task.dispatch_deadline.map(|d| d.0);
        let deadline = Span(rules::deadline(deadline).map_err(wrong)?);

        let now = self.now_ms();
        let mut due = now;
        if let Some(text) = task.schedule_time {
            let at = moment::parse(&text).ok_or("a checked time cannot be read")?;
            if at > self.now + i128::from(rules::MAX_AHEAD_MS) * 1_000_000 {
                return Err(wrong("Task.scheduleTime must be at most 30 days from now."));
            }
            due = due.max(moment::millis(at));
        }
        let (location, queue) = (&self.call.ids[0], &self.call.ids[1]);
        let id = self.task_id(&task.name)?;
        let region = route(self.tx, None)?.region;
        if region != Some(location) {
            return Err(precondition(format!(
                "A task needs an App Engine application of the project in the region of its queue, {location}. The region of the application is \"{}\".",
                region.unwrap_or_default()
            )));
        }
        let queue_seq = self.queue()?.seq;
        let taken: bool = self.tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM gcp_cloudtasks_tasks WHERE queue=?1 AND id=?2) OR EXISTS(SELECT 1 FROM gcp_cloudtasks_names WHERE queue=?1 AND id=?2 AND ended>?3)",
            params![queue_seq, id, now - rules::NAME_WINDOW_MS],
            |r| r.get(0),
        )?;
        if taken {
            return Err(exists(format!(
                "The task already exists, or a task with this name ended in the last hour (task={id:.80})."
            )));
        }
        let body = std::mem::take(&mut request.body).0;
        let spec = go_json(&Spec { request, deadline })?;
        let size = (spec.len() + body.len()) as i64;
        self.check_room(queue, queue_seq, size)?;
        self.tx.execute(
            "INSERT INTO gcp_cloudtasks_tasks(queue,id,named,bytes,created,due,spec,body) VALUES(?,?,?,?,?,?,?,?)",
            params![queue_seq, id, !task.name.is_empty(), size, now, due, spec, body],
        )?;
        let queue = self.queue()?;
        let task = self.task(&queue, &id)?;
        queue.task_reply(self.tx, &task, view)
    }

    /// The ID in the name of a new task, or a random one.
    fn task_id(&self, name: &str) -> Result<String> {
        if name.is_empty() {
            let mut random = [0; 8];
            self.host.random(&mut random)?;
            return Ok(u64::from_be_bytes(random).to_string());
        }
        let queue = crate::regional::resource(&self.call.ids[0], "queues", &self.call.ids[1]);
        let id = name.strip_prefix(&format!("{queue}/tasks/"));
        let id = id.filter(|id| rules::is_task(id)).ok_or_else(|| {
            wrong(format!("Task.name must be {queue}/tasks/TASK_ID. The ID has at most 500 letters, digits, hyphens and underscores."))
        })?;
        Ok(id.into())
    }

    fn check_room(&self, queue: &str, seq: i64, size: i64) -> Result<()> {
        let sum = |condition: &str, value: &dyn rusqlite::ToSql| {
            self.tx.query_row(
                &format!("SELECT count(*), coalesce(sum(bytes),0) FROM gcp_cloudtasks_tasks WHERE {condition}"),
                [value],
                |r| {
                    Ok(rules::Room {
                        count: r.get(0)?,
                        bytes: r.get(1)?,
                    })
                },
            )
        };
        let stored = sum("queue=?", &seq)?;
        rules::QUEUE
            .check(&format!("queue {queue}"), &stored, size)
            .map_err(exhausted)?;
        let stored = sum(
            "queue IN (SELECT seq FROM gcp_cloudtasks_queues WHERE project=?)",
            &PROJECT.get(),
        )?;
        rules::PROJECT
            .check("project", &stored, size)
            .map_err(exhausted)
    }

    fn task(&self, queue: &Queue, id: &str) -> Result<Task> {
        let found = self
            .tx
            .query_row(
                &format!("{COLUMNS} queue=? AND id=?"),
                params![queue.seq, id],
                read,
            )
            .optional()?;
        let found = found.ok_or_else(|| -> Fault {
            missing(format!(
                "The task does not exist or has ended (task={id:.80})."
            ))
        })?;
        Ok(found?)
    }

    pub fn list_tasks(&self) -> Result<Value> {
        let query = &self.call.query;
        let view = view(parameter(query, "responseView"))?;
        let queue = self.queue()?;
        let found = self
            .tx
            .prepare(&format!("{COLUMNS} queue=? ORDER BY id"))?
            .query_map([queue.seq], read)?
            .collect::<rusqlite::Result<std::result::Result<Vec<Task>, String>>>()??;
        let (found, next) = page(query, "tasks", MOST_PAGE, found, |task| task.id.clone())?;
        let mut reply = Map::new();
        if !found.is_empty() {
            let all = found
                .iter()
                .map(|task| queue.task_reply(self.tx, task, view))
                .collect::<Result<Vec<_>>>()?;
            reply.insert("tasks".into(), all.into());
        }
        if let Some(next) = next {
            reply.insert("nextPageToken".into(), next.into());
        }
        Ok(Value::Object(reply))
    }

    pub fn get_task(&self) -> Result<Value> {
        let view = view(parameter(&self.call.query, "responseView"))?;
        let queue = self.queue()?;
        let task = self.task(&queue, &self.call.ids[2])?;
        queue.task_reply(self.tx, &task, view)
    }

    pub fn delete_task(&self) -> Result<Value> {
        let queue = self.queue()?;
        let task = self.task(&queue, &self.call.ids[2])?;
        end_tasks(self.tx, queue.seq, "seq=?", task.seq, self.now_ms())?;
        Ok(empty())
    }

    /// Puts a task before all others. Neither a pause nor the rate of the queue
    /// holds it back.
    pub fn run_task(&self) -> Result<Value> {
        let why = "it has only responseView.";
        let given = decode(self.call.body, "RunTaskRequest", why, RUN)?;
        let view = view_in(&given, "RunTaskRequest")?;
        let queue = self.queue()?;
        let mut task = self.task(&queue, &self.call.ids[2])?;
        task.due = self.now_ms();
        self.tx.execute(
            "UPDATE gcp_cloudtasks_tasks SET forced=1, due=? WHERE seq=?",
            [task.due, task.seq],
        )?;
        queue.task_reply(self.tx, &task, view)
    }
}
