use super::{Event, JobMetadata, describe, inventory, parent};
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
    let parts: Vec<_> = path.split('/').take(7).collect();
    let method = match parts.as_slice() {
        ["projects", project, "locations", _, "jobs"] if !project.is_empty() => API.methods[0],
        ["projects", project, "locations", _, "jobs", id]
            if !project.is_empty() && !id.contains(':') =>
        {
            API.methods[1]
        }
        _ => {
            return API.reply(Err(unserved(
                "The simulator does not serve this Batch method.",
            )));
        }
    };
    if request.method() != http::Method::GET {
        return API.reply(Err(unserved(
            "The simulator does not serve this Batch method.",
        )));
    }
    // Batch checks the query before reading up to 64 KiB of whitespace.
    // Admit the original method, path and query through the shared owner and
    // region checks, then validate the original body before accessing state.
    let mut head = Request::new(Vec::new());
    *head.method_mut() = request.method().clone();
    *head.uri_mut() = request.uri().clone();
    *head.headers_mut() = request.headers().clone();
    let mut response = API.serve(subject, &head, |call| {
        for (name, value) in &call.query {
            if name == "$alt" || (name == "alt" && value != "json") {
                return Err(wrong(format!(
                    "Query parameter {name:?} is not supported by this method of the simulator."
                )));
            }
        }
        let body = request.body();
        if body.len() > 64 << 10 {
            return Err(wrong(
                "The request body is larger than 64 KiB or could not be read.",
            ));
        }
        if !body.is_empty() && !std::str::from_utf8(body).is_ok_and(|text| text.trim().is_empty()) {
            return Err(wrong("The request body must be empty."));
        }
        let location = &call.ids[0];
        let now = host.unix_nanos();
        let tx = db.transaction()?;
        if let Some(id) = call.ids.get(1) {
            return resource(&tx, location, describe(&tx, location, id)?, now);
        }
        let q = |name| parameter(&call.query, name);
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
    if response.status() == 400 && !API.locations.contains(&parts[3]) {
        response = rest::error(
            404,
            "NOT_FOUND",
            &format!("Resource {} was not found.", parent(parts[3])),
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
