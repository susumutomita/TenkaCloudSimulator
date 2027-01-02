//! A bounded native subset of the Dataflow v1b3 API. A job launched from the
//! Google-provided classic template Word_Count really counts the words of
//! objects in the simulated Cloud Storage and writes the result there. The
//! pipeline is code of this program: there is no template file, job graph,
//! container image or worker VM, and what needs one is refused.
use crate::front::{Fault, Result, Values, blank, first, parameters, unserved, wrong};
use crate::{OWNER, PROJECT, message, moment, rest};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use http::{Request, Response};
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::rest::Refusal;

mod jobs;
mod worker;
pub use worker::WORKER;

const PREFIX: &str = "/dataflow/v1b3/";
const REGIONS: [&str; 5] = [
    "us-central1",
    "us-east1",
    "us-west1",
    "europe-west1",
    "asia-northeast1",
];
/// The region of the methods without a location.
const DEFAULT_REGION: &str = "us-central1";
const MAX_BODY: usize = 64 << 10;
const MAX_PAGE: usize = 100;
/// The name of the one list that has the jobs of every location.
const AGGREGATED: &str = "GET jobs:aggregated";

/// The served methods of dataflow.v1b3.
const METHODS: [&str; 15] = [
    "projects.locations.templates.launch",
    "projects.locations.templates.create",
    "projects.locations.jobs.list",
    "projects.locations.jobs.get",
    "projects.locations.jobs.update",
    "projects.locations.jobs.getMetrics",
    "projects.locations.jobs.messages.list",
    "projects.templates.launch",
    "projects.templates.create",
    "projects.jobs.list",
    "projects.jobs.aggregated",
    "projects.jobs.get",
    "projects.jobs.update",
    "projects.jobs.getMetrics",
    "projects.jobs.messages.list",
];

pub fn owns(path: &str) -> bool {
    path.starts_with("/dataflow/")
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "console": true, "project": PROJECT, "locations": REGIONS,
        "endpoint": "/_simulator/providers/gcp/dataflow/v1b3",
        "reference": "/_simulator/docs/gcp-dataflow.html", "methods": METHODS,
    })))
}

/// An authorized request to a served method.
struct Call<'a> {
    /// Empty for jobs.aggregated.
    location: String,
    /// The job in the path.
    id: String,
    query: Values,
    body: &'a [u8],
}

struct Method {
    permission: &'static str,
    /// The query parameters that it reads.
    query: &'static [&'static str],
    body: bool,
    serve: fn(&mut Connection, &dyn Host, &Call<'_>) -> Result<Value>,
}

/// The served method of an HTTP method and the path after the project or the
/// location.
fn method(key: &str) -> Option<Method> {
    const LIST: &[&str] = &["filter", "pageSize", "pageToken", "view", "name"];
    const LAUNCH: &[&str] = &[
        "gcsPath",
        "validateOnly",
        "dynamicTemplate.gcsPath",
        "dynamicTemplate.stagingLocation",
    ];
    const MESSAGES: &[&str] = &[
        "minimumImportance",
        "pageSize",
        "pageToken",
        "startTime",
        "endTime",
    ];
    let (permission, query, body, serve): (_, _, _, fn(&mut _, &dyn Host, &Call<'_>) -> _) =
        match key {
            "POST templates:launch" => ("dataflow.jobs.create", LAUNCH, true, jobs::launch),
            "POST templates" => ("dataflow.jobs.create", &[], true, jobs::create),
            "GET jobs" | AGGREGATED => ("dataflow.jobs.list", LIST, false, jobs::list),
            "GET jobs/*" => ("dataflow.jobs.get", &["view"], false, jobs::get),
            "PUT jobs/*" => ("dataflow.jobs.cancel", &["updateMask"], true, jobs::update),
            "GET jobs/*/messages" => ("dataflow.messages.list", MESSAGES, false, jobs::messages),
            "GET jobs/*/metrics" => ("dataflow.metrics.get", &["startTime"], false, jobs::metrics),
            _ => return None,
        };
    Some(Method {
        permission,
        query,
        body,
        serve,
    })
}

/// Why, for the methods that a caller is most likely to try.
fn why_unserved(key: &str) -> &'static str {
    match key {
        "POST jobs" => {
            "jobs.create takes the steps that a pipeline SDK made for worker VMs, and the simulator has none. Launch the template Word_Count instead."
        }
        "POST flexTemplates:launch" => {
            "A Flex Template starts a container image, and the simulator runs none. Launch the classic template Word_Count instead."
        }
        "GET templates:get" => "The simulator holds no template file to describe.",
        "POST jobs/*:snapshot" => {
            "A snapshot saves the state of a streaming job, and the simulator runs only the batch template Word_Count."
        }
        _ => "The simulator does not serve this Dataflow method.",
    }
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    match answer(db, host, subject, request) {
        Ok(body) => rest::reply(200, &body),
        Err(Fault::Refused(refusal)) => rest::refused(&refusal),
        Err(Fault::Internal(_)) => rest::error(
            500,
            "INTERNAL",
            "The local Dataflow operation did not complete.",
        ),
    }
}

fn answer(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Result<Value> {
    let path = request.uri().path();
    let parts: Vec<String> = path
        .strip_prefix(PREFIX)
        .unwrap_or(path)
        .split('/')
        .map(|part| rest::decode(part, false).filter(|text| !text.contains('/')))
        .collect::<Option<_>>()
        .ok_or_else(|| wrong("Invalid path."))?;
    let mut call = Call {
        location: DEFAULT_REGION.into(),
        id: String::new(),
        query: Values::new(),
        body: request.body(),
    };
    let (mut key, mut project, mut regional) = (String::new(), "", false);
    if let [root, given, rest @ ..] = &parts[..]
        && root == "projects"
        && !rest.is_empty()
    {
        project = given;
        let mut rest = rest;
        if let [locations, location, tail @ ..] = rest
            && locations == "locations"
            && !tail.is_empty()
        {
            regional = true;
            call.location = location.clone();
            rest = tail;
        }
        key = format!("{} {}", request.method(), rest[0]);
        for (at, part) in rest[1..].iter().enumerate() {
            if at > 0 {
                key = format!("{key}/{part}");
                continue;
            }
            let (id, verb) = match part.split_once(':') {
                Some((id, verb)) => (id, format!(":{verb}")),
                None => (part.as_str(), String::new()),
            };
            call.id = id.into();
            key = format!("{key}/*{verb}");
        }
    }
    let served = method(&key).filter(|_| !(regional && key == AGGREGATED));
    if subject != OWNER.get() || !project.is_empty() && project != PROJECT.get() {
        let message = "The local project owner is required.";
        let permission = served.map(|m| m.permission);
        return Err(Fault::Refused(Refusal {
            code: 403,
            status: "PERMISSION_DENIED",
            message: match permission {
                Some(name) => format!("Permission {name} denied on the project: {message}"),
                None => message.into(),
            },
            permission,
        }));
    }
    let served = served.ok_or_else(|| unserved(why_unserved(&key)))?;
    if key == AGGREGATED {
        call.location.clear();
    }
    call.query = query(
        request.uri().query().unwrap_or_default(),
        served.query,
        !regional,
    )?;
    if call.query.contains_key("location") && first(&call.query, "location") != call.location {
        return Err(wrong(format!(
            "This method serves only the location {DEFAULT_REGION}, and jobs:aggregated no single one. Use the method under projects.locations."
        )));
    }
    if !call.location.is_empty() && !REGIONS.contains(&call.location.as_str()) {
        let regions = REGIONS.join(", ");
        return Err(wrong(format!(
            "The simulator serves Dataflow only in {regions}."
        )));
    }
    if call.body.len() > MAX_BODY {
        return Err(wrong(
            "The request body is larger than 64 KiB or could not be read.",
        ));
    }
    if !served.body && !blank(call.body) {
        return Err(wrong("The request body must be empty."));
    }
    if served.body && !rest::is_json(request.headers()) {
        return Err(wrong("The request body must be application/json."));
    }
    (served.serve)(db, host, &call)
}

fn query(raw: &str, known: &[&str], located: bool) -> Result<Values> {
    let values = parameters(raw).ok_or_else(|| wrong("Malformed query parameters."))?;
    for (name, given) in &values {
        let common = name == "prettyPrint" || name == "alt" && first(&values, name) == "json";
        if !common && !known.contains(&name.as_str()) && !(located && name == "location") {
            let name = message::quoted(name.get(..64).unwrap_or(name), 64);
            return Err(wrong(format!(
                "Query parameter {name} is not supported by this method of the simulator."
            )));
        }
        if given.len() != 1 {
            return Err(wrong(format!("Query parameter {name} must appear once.")));
        }
    }
    Ok(values)
}

impl Call<'_> {
    fn first(&self, parameter: &str) -> &str {
        first(&self.query, parameter)
    }

    /// Reads a query parameter that is one of names: the index of the name, 0
    /// when none is given.
    fn choice(&self, parameter: &str, names: &[&str]) -> Result<usize> {
        let given = self.first(parameter);
        if given.is_empty() {
            return Ok(0);
        }
        names.iter().position(|name| *name == given).ok_or_else(|| {
            let names = names.join(", ");
            wrong(format!("{parameter} must be one of {names}."))
        })
    }

    /// Reads a query parameter that is a time. The first moment of the year 1
    /// counts as no time.
    fn moment(&self, parameter: &str) -> Result<Option<i128>> {
        const NEVER: i128 = -62_135_596_800 * moment::SECOND;
        let text = self.first(parameter);
        if text.is_empty() {
            return Ok(None);
        }
        let at = moment::parse(text)
            .ok_or_else(|| wrong(format!("{parameter} must be an RFC 3339 time.")))?;
        Ok(Some(at).filter(|at| *at != NEVER))
    }

    /// The part of all that the request asks for, and the token of the next
    /// page. all has the order of its keys, in which after compares two of
    /// them. A token holds the list with its filters and the key of the last
    /// item. The reader is the owner, so a changed token shows nothing new.
    fn page<T>(
        &self,
        list: &str,
        mut all: Vec<T>,
        after: fn(&[u8], &[u8]) -> bool,
        key: impl Fn(&T) -> String,
    ) -> Result<(Vec<T>, Option<String>)> {
        let mut size = MAX_PAGE;
        let text = self.first("pageSize");
        if !text.is_empty() {
            let n = text
                .parse::<i64>()
                .ok()
                .and_then(|n| usize::try_from(n).ok())
                .ok_or_else(|| wrong("pageSize must be a whole number that is not negative."))?;
            if n > 0 {
                size = n.min(MAX_PAGE);
            }
        }
        let token = self.first("pageToken");
        if !token.is_empty() {
            let raw = URL_SAFE_NO_PAD.decode(token).unwrap_or_default();
            let last = raw
                .strip_prefix(format!("{list}\n").as_bytes())
                .ok_or_else(|| {
                    wrong("The page token is not one of this list with these filters.")
                })?;
            // The item of the token may be gone: skip all that is not after it.
            all.retain(|item| after(key(item).as_bytes(), last));
        }
        if all.len() <= size {
            return Ok((all, None));
        }
        all.truncate(size);
        let last = all.last().map(&key).unwrap_or_default();
        let token = URL_SAFE_NO_PAD.encode(format!("{list}\n{last}"));
        Ok((all, Some(token)))
    }
}
