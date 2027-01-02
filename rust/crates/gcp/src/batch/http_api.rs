use super::{Event, JobMetadata, describe, inventory, operation, parent, task, tasks, withdraw};
use crate::front::{Result, Service, parameter, unserved, wrong};
use crate::{PROJECT, moment, rest};
use http::{HeaderValue, Request, Response, header};
use rusqlite::{Connection, Transaction};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use tenka_sim_core::Host;

const PREFIX: &str = "/batch/v1/";
const API: Service = Service {
    name: "Batch",
    prefix: PREFIX,
    locations: &[
        "us-central1",
        "us-east1",
        "us-west1",
        "europe-west1",
        "asia-northeast1",
    ],
    methods: &[
        (
            "GET locations/*/jobs",
            "projects.locations.jobs.list",
            "batch.jobs.list",
            &["pageSize", "pageToken", "orderBy"],
            0,
        ),
        (
            "GET locations/*/jobs/*",
            "projects.locations.jobs.get",
            "batch.jobs.get",
            &[],
            0,
        ),
        (
            "GET locations/*/jobs/*/taskGroups/*/tasks",
            "projects.locations.jobs.taskGroups.tasks.list",
            "batch.tasks.list",
            &["pageSize", "pageToken"],
            0,
        ),
        (
            "GET locations/*/jobs/*/taskGroups/*/tasks/*",
            "projects.locations.jobs.taskGroups.tasks.get",
            "batch.tasks.get",
            &[],
            0,
        ),
        (
            "GET locations/*/operations/*",
            "projects.locations.operations.get",
            "batch.operations.get",
            &[],
            0,
        ),
        (
            "POST locations/*/jobs/*:cancel",
            "projects.locations.jobs.cancel",
            "",
            &[],
            64 << 10,
        ),
        (
            "DELETE locations/*/jobs/*",
            "projects.locations.jobs.delete",
            "batch.jobs.delete",
            &[],
            0,
        ),
    ],
    unserved: &[],
    valid_id: |_, id| !id.is_empty(),
};

pub fn owns(path: &str) -> bool {
    path.starts_with(PREFIX)
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "project": PROJECT, "locations": API.locations, "methods": API.ids(),
        "endpoint": "/_simulator/providers/gcp/batch/v1", "console": false
    })))
}

// The stored Go job has one task group and one runnable. Accept only the
// documented inert fields. An environment or any extension makes the whole
// response unsupported, including when it occurs in a later row of a page.
#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Spec {
    priority: Option<String>,
    task_groups: [Group; 1],
}

#[derive(Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Group {
    task_count: String,
    task_spec: Task,
    #[serde(skip_serializing_if = "Option::is_none")]
    parallelism: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    scheduling_policy: Option<String>,
}

#[derive(Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Task {
    runnables: [Runnable; 1],
    #[serde(skip_serializing_if = "Option::is_none")]
    max_retry_count: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    max_run_duration: Option<String>,
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Runnable {
    script: Script,
    #[serde(skip_serializing_if = "Option::is_none")]
    timeout: Option<String>,
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Script {
    text: String,
}

fn resource(tx: &Transaction<'_>, location: &str, job: JobMetadata, now: i128) -> Result<Value> {
    let id = job.name.rsplit('/').next().unwrap_or_default();
    let [spec, events, started, ended]: [String; 4] = tx.query_row(
        "SELECT spec, events, started, ended FROM gcp_batch_jobs
         WHERE project=? AND location=? AND id=?",
        [PROJECT.get(), location, id],
        |r| Ok([r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?]),
    )?;
    let unsupported = || unserved("The saved Batch job cannot be represented by this build.");
    let spec: Spec = serde_json::from_str(&spec).map_err(|_| unsupported())?;
    if spec.priority != job.priority {
        return Err(unsupported());
    }
    let mut body = serde_json::to_value(&job)?;
    body["taskGroups"] = serde_json::to_value(spec.task_groups)?;
    body["taskGroups"][0]["name"] = json!(format!("{}/taskGroups/group0", job.name));
    let events: Vec<Event> = serde_json::from_str(&events)?;
    if !events.is_empty() {
        body["status"]["statusEvents"] = serde_json::to_value(events)?;
    }
    if !started.is_empty() {
        let from = moment::parse(&started).ok_or_else(unsupported)?;
        let to = if ended.is_empty() {
            now / 1000 * 1000
        } else {
            moment::parse(&ended).ok_or_else(unsupported)?
        };
        let elapsed = (to - from).max(0);
        let mut seconds = format!(
            "{}.{:09}",
            elapsed / moment::SECOND,
            elapsed % moment::SECOND
        );
        seconds.truncate(seconds.trim_end_matches('0').trim_end_matches('.').len());
        body["status"]["runDuration"] = json!(format!("{seconds}s"));
    }
    Ok(body)
}

fn check_body(request: &Request<Vec<u8>>, cancel: bool) -> Result<()> {
    let body = request.body();
    if body.len() > 64 << 10 {
        return Err(wrong(
            "The request body is larger than 64 KiB or could not be read.",
        ));
    }
    let body = std::str::from_utf8(body).map_or(body.as_slice(), |s| s.trim().as_bytes());
    if !body.is_empty() {
        if !cancel {
            return Err(wrong("The request body must be empty."));
        }
        if !rest::is_json(request.headers()) {
            return Err(wrong("The request body must be application/json."));
        }
        match serde_json::from_slice(body) {
            Ok(Value::Null) => (),
            Ok(Value::Object(fields)) if fields.is_empty() => (),
            _ => {
                return Err(wrong(
                    "The cancel request must be an empty JSON object; requestId is not supported by the simulator.",
                ));
            }
        }
    }
    Ok(())
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let path = request
        .uri()
        .path()
        .strip_prefix(PREFIX)
        .unwrap_or_default();
    let parts: Vec<_> = path.split('/').take(11).collect();
    let unsupported = || {
        API.reply(Err(unserved(
            "The simulator does not serve this Batch method.",
        )))
    };
    let ["projects", project, "locations", region, tail @ ..] = parts.as_slice() else {
        return unsupported();
    };
    if project.is_empty() {
        return unsupported();
    }
    let method = match (request.method().as_str(), tail) {
        ("GET", ["jobs"]) => API.methods[0],
        ("GET", ["jobs", id]) if !id.contains(':') => API.methods[1],
        ("GET", ["jobs", _, "taskGroups", _, "tasks"]) => API.methods[2],
        ("GET", ["jobs", _, "taskGroups", _, "tasks", _]) => API.methods[3],
        ("GET", ["operations", _]) => API.methods[4],
        ("POST", ["jobs", id]) if id.ends_with(":cancel") => API.methods[5],
        ("DELETE", ["jobs", id]) if !id.contains(':') => API.methods[6],
        _ => return unsupported(),
    };
    // Batch checks the query before reading the bounded body.
    // Admit the original method, path and query through the shared owner and
    // region checks, then validate the original body before accessing state.
    let mut head = Request::new(Vec::new());
    *head.method_mut() = request.method().clone();
    *head.uri_mut() = request.uri().clone();
    *head.headers_mut() = request.headers().clone();
    let mut response = API.serve(subject, &head, |call| {
        if call.key() != method.0 {
            return Err(unserved("The simulator does not serve this Batch method."));
        }
        for (name, value) in &call.query {
            if name == "$alt" || (name == "alt" && value != "json") {
                return Err(wrong(format!(
                    "Query parameter {name:?} is not supported by this method of the simulator."
                )));
            }
        }
        let cancel = request.method() == http::Method::POST;
        check_body(request, cancel)?;
        let location = &call.ids[0];
        let q = |name| parameter(&call.query, name);
        let tx = db.transaction()?;
        match call.ids.as_slice() {
            [_, job, group, id] => return task(&tx, location, job, group, id),
            [_, job, group] => {
                return tasks(&tx, location, job, group, q("pageSize"), q("pageToken"));
            }
            [_, id] if cancel || request.method() == http::Method::DELETE => {
                // The Go server looks up the literal path ID on state changes.
                let raw = tail[1].strip_suffix(":cancel").unwrap_or(tail[1]);
                if id != raw || location != region {
                    return Err(crate::front::missing(format!(
                        "Resource {}/jobs/{raw} was not found.",
                        parent(region)
                    )));
                }
                let change = if cancel {
                    withdraw::Change::Cancel
                } else {
                    withdraw::Change::Delete
                };
                let result = withdraw::apply(&tx, host, location, id, change)?;
                tx.commit()?;
                return Ok(result);
            }
            [_, id] if tail[0] == "operations" => return operation(&tx, location, id),
            [_, id] => {
                return resource(
                    &tx,
                    location,
                    describe(&tx, location, id)?,
                    host.unix_nanos(),
                );
            }
            [_] => (),
            _ => return Err(unserved("The simulator does not serve this Batch method.")),
        }
        let now = host.unix_nanos();
        let page = inventory(&tx, location, q("orderBy"), q("pageSize"), q("pageToken"))?;
        let jobs = page
            .jobs
            .into_iter()
            .map(|job| resource(&tx, location, job, now))
            .collect::<Result<Vec<_>>>()?;
        let mut body = json!({"jobs":jobs});
        if let Some(token) = page.next_page_token {
            body["nextPageToken"] = json!(token);
        }
        Ok(body)
    });
    // Shared admission rejects unknown regions with 400. Batch uses 404.
    if response.status() == 400 && !API.locations.contains(region) {
        response = rest::error(
            404,
            "NOT_FOUND",
            &format!("Resource {} was not found.", parent(region)),
        );
    }
    response.headers_mut().insert(
        "x-simulator-gcp-permission",
        HeaderValue::from_static(method.2),
    );
    response.headers_mut().insert(
        header::CONTENT_TYPE,
        HeaderValue::from_static("application/json; charset=utf-8"),
    );
    response.body_mut().push(b'\n');
    response
}
