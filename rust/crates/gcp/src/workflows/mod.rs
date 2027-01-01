//! Workflows and Workflow Executions of the local project. The source of a
//! workflow is built when it is deployed, and its executions run in this
//! process.
use crate::{
    PROJECT,
    front::{
        self, Result, Service, empty, exhausted, exists as taken, missing, parameter, precondition,
        wrong,
    },
    jobs::{Bell, Runs, Worker},
    message::{self, Fields, Kind, trimmed},
    regional::{Change, PAGING, Regional, is_operation, newest_first},
    rest::Checked,
    retention::History,
};
use http::{Request, Response};
use rusqlite::{Connection, Transaction, params};
use serde_json::{Map, Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::scheduler_locations::REGIONS;

mod language;
mod store;
#[cfg(test)]
mod tests;
mod worker;

const PREFIX: &str = "/workflows/v1/";
const EXECUTIONS_PREFIX: &str = "/workflowexecutions/v1/";

const MOST_WORKFLOWS: usize = 100;
const MOST_VARIABLES: usize = 20; // of the environment of a workflow
const MOST_VARIABLE: usize = 4 << 10;
const MOST_DESCRIPTION: usize = 1000; // characters
const MOST_STEPS: usize = 1000; // in the history of an execution
const MOST_ARGUMENT: usize = 512 << 10;
const WORKFLOW_BODY: usize = 1 << 20;
// A JSON text in a JSON text can take six bytes for one.
const EXECUTION_BODY: usize = 6 * MOST_ARGUMENT + (64 << 10);

static BELL: Bell = Bell::new();
static RUNS: Runs = Runs::new();
/// Runs the executions.
pub static WORKER: Worker = Worker {
    name: "Workflows",
    bell: &BELL,
    step: worker::step,
};

const REGIONAL: Regional = Regional {
    name: "workflows",
    history: History::Workflows,
    metadata: "google.cloud.workflows.v1.OperationMetadata",
    locations: &REGIONS,
};

static DEPLOY: Service = Service {
    name: "Workflows",
    prefix: PREFIX,
    locations: REGIONAL.locations,
    methods: crate::regional_methods!(
        "workflows",
        [
            (
                "POST locations/*/workflows",
                "projects.locations.workflows.create",
                "workflows.workflows.create",
                &["workflowId"],
                WORKFLOW_BODY
            ),
            (
                "GET locations/*/workflows",
                "projects.locations.workflows.list",
                "workflows.workflows.list",
                PAGING,
                0
            ),
            (
                "GET locations/*/workflows/*",
                "projects.locations.workflows.get",
                "workflows.workflows.get",
                &["revisionId"],
                0
            ),
            (
                "PATCH locations/*/workflows/*",
                "projects.locations.workflows.patch",
                "workflows.workflows.update",
                &["updateMask"],
                WORKFLOW_BODY
            ),
            (
                "DELETE locations/*/workflows/*",
                "projects.locations.workflows.delete",
                "workflows.workflows.delete",
                &[],
                0
            ),
            (
                "GET locations/*/workflows/*:listRevisions",
                "projects.locations.workflows.listRevisions",
                "workflows.workflows.listRevision",
                PAGING,
                0
            ),
        ]
    ),
    unserved: &[(
        "DELETE locations/*/operations/*",
        "The simulator removes old operations itself.",
    )],
    valid_id,
};

static EXECUTE: Service = Service {
    name: "Workflow Executions",
    prefix: EXECUTIONS_PREFIX,
    locations: REGIONAL.locations,
    methods: &[
        (
            "POST locations/*/workflows/*/executions",
            "projects.locations.workflows.executions.create",
            "workflows.executions.create",
            &[],
            EXECUTION_BODY,
        ),
        (
            "GET locations/*/workflows/*/executions",
            "projects.locations.workflows.executions.list",
            "workflows.executions.list",
            &["pageSize", "pageToken", "view"],
            0,
        ),
        (
            "GET locations/*/workflows/*/executions/*",
            "projects.locations.workflows.executions.get",
            "workflows.executions.get",
            &["view"],
            0,
        ),
        (
            "POST locations/*/workflows/*/executions/*:cancel",
            "projects.locations.workflows.executions.cancel",
            "workflows.executions.cancel",
            &[],
            1 << 10,
        ),
        (
            "POST locations/*/workflows/*/executions/*:deleteExecutionHistory",
            "projects.locations.workflows.executions.deleteExecutionHistory",
            "workflows.executions.cancel",
            &[],
            1 << 10,
        ),
        (
            "GET locations/*/workflows/*/executions/*/stepEntries",
            "projects.locations.workflows.executions.stepEntries.list",
            "workflows.stepEntries.list",
            PAGING,
            0,
        ),
        (
            "GET locations/*/workflows/*/executions/*/stepEntries/*",
            "projects.locations.workflows.executions.stepEntries.get",
            "workflows.stepEntries.get",
            &[],
            0,
        ),
    ],
    unserved: &[
        (
            "GET locations/*/workflows/*/executions/*:exportData",
            "The simulator does not export the data of an execution. Read the execution and its step entries.",
        ),
        (
            "GET locations/*/workflows/*/executions/*/callbacks",
            "The simulator has no callback endpoints for a workflow.",
        ),
        (
            "POST locations/*/workflows/*:triggerPubsubExecution",
            "Only Eventarc calls this method.",
        ),
    ],
    valid_id,
};

const LOG_LEVEL: Kind = Kind::Enum(
    "callLogLevel",
    &[
        "CALL_LOG_LEVEL_UNSPECIFIED",
        "LOG_ALL_CALLS",
        "LOG_ERRORS_ONLY",
        "LOG_NONE",
    ],
);
const HISTORY_LEVEL: Kind = Kind::Enum(
    "executionHistoryLevel",
    &[
        "EXECUTION_HISTORY_LEVEL_UNSPECIFIED",
        "EXECUTION_HISTORY_BASIC",
        "EXECUTION_HISTORY_DETAILED",
    ],
);

const WORKFLOW: Fields = &[
    ("name", Kind::Text),
    ("description", Kind::Text),
    (
        "state",
        Kind::Enum("state", &["STATE_UNSPECIFIED", "ACTIVE", "UNAVAILABLE"]),
    ),
    ("revisionId", Kind::Text),
    ("createTime", Kind::Text),
    ("updateTime", Kind::Text),
    ("revisionCreateTime", Kind::Text),
    ("labels", Kind::Labels),
    ("sourceContents", Kind::Text),
    ("callLogLevel", LOG_LEVEL),
    ("executionHistoryLevel", HISTORY_LEVEL),
    ("userEnvVars", Kind::Texts),
];
/// What a patch can change.
const CHANGEABLE: &[&str] = &[
    "description",
    "labels",
    "sourceContents",
    "callLogLevel",
    "executionHistoryLevel",
    "userEnvVars",
];

const STEP: Fields = &[("routine", Kind::Text), ("step", Kind::Text)];
const POSITION: Fields = &[
    ("line", Kind::Text),
    ("column", Kind::Text),
    ("length", Kind::Text),
];
const TRACE: Fields = &[(
    "elements",
    Kind::List(&Kind::Object(&[
        ("step", Kind::Text),
        ("routine", Kind::Text),
        ("position", Kind::Object(POSITION)),
    ])),
)];
const EXECUTION: Fields = &[
    ("name", Kind::Text),
    ("createTime", Kind::Text),
    ("startTime", Kind::Text),
    ("endTime", Kind::Text),
    ("duration", Kind::Text),
    ("state", Kind::Text),
    ("argument", Kind::Text),
    ("result", Kind::Text),
    (
        "error",
        Kind::Object(&[
            ("payload", Kind::Text),
            ("context", Kind::Text),
            ("stackTrace", Kind::Object(TRACE)),
        ]),
    ),
    ("workflowRevisionId", Kind::Text),
    ("callLogLevel", LOG_LEVEL),
    (
        "status",
        Kind::Object(&[("currentSteps", Kind::List(&Kind::Object(STEP)))]),
    ),
    ("labels", Kind::Labels),
    ("disableConcurrencyQuotaOverflowBuffering", Kind::Flag),
    ("executionHistoryLevel", HISTORY_LEVEL),
];

pub fn owns(path: &str) -> bool {
    path.starts_with(PREFIX) || path.starts_with(EXECUTIONS_PREFIX)
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "project": PROJECT, "locations": REGIONAL.locations,
        "reference": "/_simulator/docs/gcp-workflows.html",
        "endpoint": "/_simulator/providers/gcp/workflows/v1",
        "methods": DEPLOY.ids(),
        "executionsEndpoint": "/_simulator/providers/gcp/workflowexecutions/v1",
        "executionsMethods": EXECUTE.ids(),
    })))
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let api = if request.uri().path().starts_with(PREFIX) {
        &DEPLOY
    } else {
        &EXECUTE
    };
    api.serve(subject, request, |call| {
        let mut after = After::default();
        let tx = db.transaction()?;
        let reply = answer(&tx, host, call, &mut after)?;
        tx.commit()?;
        for id in &after.ended {
            RUNS.stop(id);
        }
        if after.notify {
            notify();
        }
        Ok(reply)
    })
}

/// What a request does when its change is stored.
#[derive(Default)]
struct After {
    /// The executions whose runs must stop.
    ended: Vec<String>,
    /// There may be an execution to run.
    notify: bool,
}

fn answer(
    tx: &Transaction<'_>,
    host: &dyn Host,
    call: &Checked<'_>,
    after: &mut After,
) -> Result<Value> {
    if let Some(reply) = REGIONAL.answer(tx, call)? {
        return Ok(reply);
    }
    let id = |at: usize| call.ids.get(at).map_or("", String::as_str);
    let workflow = (id(0), id(1));
    let execution = (id(0), id(1), id(2));
    match call.key().split_once(" locations/*/workflows") {
        Some(("POST", "")) => create(tx, host, call, id(0)),
        Some(("GET", "")) => list(tx, call, id(0)),
        Some(("GET", "/*")) => get(tx, call, workflow),
        Some(("PATCH", "/*")) => patch(tx, host, call, workflow),
        Some(("DELETE", "/*")) => delete(tx, host, workflow, after),
        Some(("GET", "/*:listRevisions")) => revisions(tx, call, workflow),
        Some(("POST", "/*/executions")) => {
            after.notify = true;
            create_execution(tx, host, call, workflow)
        }
        Some(("GET", "/*/executions")) => list_executions(tx, call, workflow),
        Some(("GET", "/*/executions/*")) => {
            let full = view(call, true)?;
            Ok(store::execution(tx, execution, full)?.members.into())
        }
        Some(("POST", "/*/executions/*:cancel")) => cancel(tx, host, call, execution, after),
        Some(("POST", "/*/executions/*:deleteExecutionHistory")) => {
            delete_history(tx, call, execution)
        }
        Some(("GET", "/*/executions/*/stepEntries")) => list_steps(tx, call, execution),
        Some(("GET", "/*/executions/*/stepEntries/*")) => step(tx, execution, id(3)),
        _ => Err("a method has no answer".into()),
    }
}

fn valid_id(collection: &str, id: &str) -> bool {
    let b = id.as_bytes();
    let digits = |b: &[u8]| b.iter().all(u8::is_ascii_digit);
    match collection {
        "operations" => is_operation(id),
        "workflows" => {
            (1..=64).contains(&b.len())
                && b[0].is_ascii_alphabetic()
                && b[b.len() - 1].is_ascii_alphanumeric()
                && b.iter()
                    .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_'))
        }
        "executions" => {
            b.len() == 36
                && b.iter().enumerate().all(|(i, b)| match i {
                    8 | 13 | 18 | 23 => *b == b'-',
                    _ => matches!(b, b'0'..=b'9' | b'a'..=b'f'),
                })
        }
        "stepEntries" => (1..=10).contains(&b.len()) && b[0] != b'0' && digits(b),
        _ => false,
    }
}

fn check_levels(message: &Map<String, Value>) -> Result<()> {
    let level = |member| message.get(member).and_then(Value::as_str);
    if level("callLogLevel").is_some_and(|level| level != "LOG_NONE") {
        return Err(wrong(
            "The simulator has no Cloud Logging for workflows, so callLogLevel can only be LOG_NONE.",
        ));
    }
    if level("executionHistoryLevel") == Some("EXECUTION_HISTORY_DETAILED") {
        return Err(wrong(
            "The simulator does not keep the variables of each step, so executionHistoryLevel can only be EXECUTION_HISTORY_BASIC.",
        ));
    }
    Ok(())
}

fn text<'a>(message: &'a Map<String, Value>, member: &str) -> &'a str {
    message.get(member).and_then(Value::as_str).unwrap_or("")
}

/// Refuses a workflow that the simulator cannot store.
fn check(workflow: &Map<String, Value>) -> Result<()> {
    if text(workflow, "description").chars().count() > MOST_DESCRIPTION {
        return Err(wrong(format!(
            "The description has more than {MOST_DESCRIPTION} characters."
        )));
    }
    check_levels(workflow)?;
    let none = Map::new();
    let variables = workflow.get("userEnvVars").and_then(Value::as_object);
    let variables = variables.unwrap_or(&none);
    if variables.len() > MOST_VARIABLES {
        return Err(wrong(format!(
            "A workflow has at most {MOST_VARIABLES} environment variables."
        )));
    }
    for (name, value) in variables {
        if name.is_empty() || name.starts_with("GOOGLE") || name.starts_with("WORKFLOWS") {
            return Err(wrong(
                "The name of an environment variable must not be empty and must not begin with GOOGLE or WORKFLOWS.",
            ));
        }
        if name.len() + 1 + value.as_str().unwrap_or("").len() > MOST_VARIABLE {
            return Err(wrong(format!(
                "An environment variable takes at most {MOST_VARIABLE} bytes with its name."
            )));
        }
    }
    Ok(())
}

fn build(source: &str) -> Result<()> {
    if source.is_empty() {
        return Err(wrong("sourceContents is required."));
    }
    language::build(source).map(|_| ()).map_err(wrong)
}

fn read(call: &Checked<'_>) -> Result<Map<String, Value>> {
    let why = "The simulator has no service accounts, encryption keys or tags for a workflow.";
    Ok(message::decode(call.body, "Workflow", why, WORKFLOW)?)
}

/// Records the operation of a change.
fn report(
    tx: &Transaction<'_>,
    host: &dyn Host,
    (location, id): (&str, &str),
    verb: &str,
) -> Result<Value> {
    let (kind, response) = match verb {
        "delete" => ("google.protobuf.Empty", empty()),
        _ => (
            "google.cloud.workflows.v1.Workflow",
            store::workflow(tx, location, id)?.members.into(),
        ),
    };
    let change = Change {
        verb,
        target: &store::name(location, id),
        kind,
        response,
        more: Map::from_iter([("apiVersion".into(), "v1".into())]),
    };
    REGIONAL.done(tx, host, location, change)
}

fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    call: &Checked<'_>,
    location: &str,
) -> Result<Value> {
    let id = parameter(&call.query, "workflowId");
    if !valid_id("workflows", id) {
        return Err(wrong(
            "workflowId must have 1 to 64 letters, digits, underscores and hyphens. It begins with a letter and ends with a letter or a digit.",
        ));
    }
    let given = read(call)?;
    let environment = store::stored(given.get("userEnvVars"))?;
    let w = trimmed(given, WORKFLOW);
    check(&w)?;
    let source = text(&w, "sourceContents");
    build(source)?;
    let (count, exists): (i64, bool) = tx.query_row(
        "SELECT COUNT(*), TOTAL(location=? AND id=?)>0 FROM gcp_workflows WHERE project=?",
        [location, id, PROJECT.get()],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if exists {
        let name = store::name(location, id);
        return Err(taken(format!("The workflow {name} already exists.")));
    }
    if count >= MOST_WORKFLOWS as i64 {
        return Err(exhausted(format!(
            "The simulator holds at most {MOST_WORKFLOWS} workflows."
        )));
    }
    let now = store::now(host);
    tx.execute(
        "INSERT INTO gcp_workflows(project,location,id,description,labels,log_level,history_level,revision,created,updated) VALUES(?,?,?,?,?,?,?,0,?,?)",
        params![
            PROJECT.get(),
            location,
            id,
            text(&w, "description"),
            store::stored(w.get("labels"))?,
            text(&w, "callLogLevel"),
            text(&w, "executionHistoryLevel"),
            now,
            now
        ],
    )?;
    store::revise(tx, host, (location, id), 1, (source, &environment, &now))?;
    report(tx, host, (location, id), "create")
}

fn patch(
    tx: &Transaction<'_>,
    host: &dyn Host,
    call: &Checked<'_>,
    (location, id): (&str, &str),
) -> Result<Value> {
    let given = trimmed(read(call)?, WORKFLOW);
    let source = text(&given, "sourceContents");
    if !source.is_empty() {
        build(source)?;
    }
    let all = CHANGEABLE.join(",");
    let mask = match parameter(&call.query, "updateMask") {
        "" => &all,
        mask => mask,
    };
    let stored = store::workflow(tx, location, id)?;
    let w = message::merge(mask, CHANGEABLE, WORKFLOW, &stored.members, &given)?;
    let source = text(&w, "sourceContents");
    if source.is_empty() {
        return Err(wrong("sourceContents is required."));
    }
    check(&w)?;
    let now = store::now(host);
    front::one(tx.execute(
        "UPDATE gcp_workflows SET description=?, labels=?, log_level=?, history_level=?, updated=? WHERE project=? AND location=? AND id=?",
        params![
            text(&w, "description"),
            store::stored(w.get("labels"))?,
            text(&w, "callLogLevel"),
            text(&w, "executionHistoryLevel"),
            now,
            PROJECT.get(),
            location,
            id
        ],
    )?)?;
    let environment = store::stored(w.get("userEnvVars"))?;
    if source != stored.text("sourceContents") || environment != stored.environment {
        let ordinal = stored
            .text("revisionId")
            .split_once('-')
            .and_then(|(ordinal, _)| ordinal.parse::<u64>().ok())
            .ok_or("the ID of a revision is damaged")?;
        let revision = (source, environment.as_str(), now.as_str());
        store::revise(tx, host, (location, id), ordinal + 1, revision)?;
    }
    report(tx, host, (location, id), "update")
}

fn delete(
    tx: &Transaction<'_>,
    host: &dyn Host,
    (location, id): (&str, &str),
    after: &mut After,
) -> Result<Value> {
    let left = store::executions(tx, (location, id), false, "ended=''", &[])?;
    after.ended.extend(left.into_iter().map(|x| x.id));
    let changed = tx.execute(
        "DELETE FROM gcp_workflows WHERE project=? AND location=? AND id=?",
        [PROJECT.get(), location, id],
    )?;
    if changed != 1 {
        let name = store::name(location, id);
        return Err(missing(format!("The workflow {name} does not exist.")));
    }
    report(tx, host, (location, id), "delete")
}

fn list(tx: &Connection, call: &Checked<'_>, location: &str) -> Result<Value> {
    let all = store::workflows(tx, location, "r.seq=w.revision ORDER BY w.id", &[])?;
    front::list(
        &call.query,
        "workflows",
        MOST_WORKFLOWS,
        all,
        // All have the same prefix.
        |w| w.text("name").rsplit('/').next().unwrap_or("").to_owned(),
        |w| w.members.clone().into(),
    )
}

fn get(tx: &Connection, call: &Checked<'_>, (location, id): (&str, &str)) -> Result<Value> {
    let revision = call.query.get("revisionId");
    let valid = |text: &str| {
        text.len() == 10
            && text.bytes().enumerate().all(|(i, b)| match i {
                0..6 => b.is_ascii_digit(),
                6 => b == b'-',
                _ => matches!(b, b'0'..=b'9' | b'a'..=b'f'),
            })
    };
    if revision.is_some_and(|text| !valid(text)) {
        return Err(wrong(
            "revisionId must be the ID of a revision, such as 000001-a4d.",
        ));
    }
    let current = store::workflow(tx, location, id)?;
    let Some(revision) = revision else {
        return Ok(current.members.into());
    };
    let found = store::workflows(tx, location, "w.id=? AND r.id=?", &[&id, revision])?;
    match found.into_iter().next() {
        Some(w) => Ok(w.members.into()),
        None => Err(missing(format!(
            "The revision {revision} of the workflow {} does not exist.",
            current.text("name")
        ))),
    }
}

fn revisions(tx: &Connection, call: &Checked<'_>, (location, id): (&str, &str)) -> Result<Value> {
    store::workflow(tx, location, id)?;
    let all = store::workflows(tx, location, "w.id=? ORDER BY r.seq DESC", &[&id])?;
    front::list(
        &call.query,
        "workflows",
        100,
        all,
        |w| newest_first(w.revision),
        |w| w.members.clone().into(),
    )
}

/// Refuses an argument that no execution can take.
fn check_argument(text: &str) -> Result<()> {
    if text.len() > MOST_ARGUMENT {
        return Err(wrong(format!(
            "The argument is larger than {MOST_ARGUMENT} bytes."
        )));
    }
    if text.is_empty() {
        return Ok(());
    }
    language::check_json(text)
        .map_err(|error| wrong(format!("The argument must be a JSON text: {error}.")))
}

fn create_execution(
    tx: &Transaction<'_>,
    host: &dyn Host,
    call: &Checked<'_>,
    (location, workflow): (&str, &str),
) -> Result<Value> {
    let why = "It is not a member of an execution, or the simulator does not have it.";
    let given = message::decode(call.body, "Execution", why, EXECUTION)?;
    // What the service sets itself is not read.
    let x = trimmed(given, EXECUTION);
    check_levels(&x)?;
    let argument = text(&x, "argument");
    check_argument(argument)?;
    let new = store::New {
        argument,
        labels: x.get("labels"),
        log_level: text(&x, "callLogLevel"),
        history_level: text(&x, "executionHistoryLevel"),
        unbuffered: x.contains_key("disableConcurrencyQuotaOverflowBuffering"),
    };
    Ok(store::start(tx, host, location, workflow, &new)?
        .members
        .into())
}

/// Whether the caller wants all of an execution. standard is for none or an
/// unspecified view.
fn view(call: &Checked<'_>, standard: bool) -> Result<bool> {
    let text = parameter(&call.query, "view");
    // The name of the enum, or its number.
    let given = match text.parse::<u64>() {
        Ok(n) if !text.starts_with('+') => n.into(),
        _ => Value::from(text),
    };
    let given = (!text.is_empty()).then_some(&given);
    let names = &["EXECUTION_VIEW_UNSPECIFIED", "BASIC", "FULL"];
    Ok(match message::enumeration(given, "view", names)? {
        "FULL" => true,
        "BASIC" => false,
        _ => standard,
    })
}

fn list_executions(tx: &Connection, call: &Checked<'_>, of: (&str, &str)) -> Result<Value> {
    let full = view(call, false)?;
    store::workflow(tx, of.0, of.1)?;
    let all = store::executions(tx, of, full, "1 ORDER BY seq DESC", &[])?;
    front::list(
        &call.query,
        "executions",
        100,
        all,
        |x| newest_first(x.seq),
        |x| x.members.clone().into(),
    )
}

/// Refuses a body with members, for the methods that take none.
fn nothing(call: &Checked<'_>, name: &str) -> Result<()> {
    message::decode(call.body, name, "It has no members.", &[])?;
    Ok(())
}

fn cancel(
    tx: &Transaction<'_>,
    host: &dyn Host,
    call: &Checked<'_>,
    of: (&str, &str, &str),
    after: &mut After,
) -> Result<Value> {
    nothing(call, "CancelExecutionRequest")?;
    let x = store::execution(tx, of, false)?;
    if x.ended {
        return Err(precondition(format!(
            "The execution is {} and cannot be cancelled.",
            x.state
        )));
    }
    let how = store::Outcome {
        state: "CANCELLED",
        result: String::new(),
        error: Value::Null,
    };
    store::finish(tx, host, x.seq, &how)?;
    after.ended.push(x.id);
    after.notify = true;
    Ok(store::execution(tx, of, true)?.members.into())
}

fn delete_history(tx: &Connection, call: &Checked<'_>, of: (&str, &str, &str)) -> Result<Value> {
    nothing(call, "DeleteExecutionHistoryRequest")?;
    let x = store::execution(tx, of, false)?;
    if !x.ended {
        return Err(precondition(format!(
            "The execution is {}. Its history can be deleted when it has ended.",
            x.state
        )));
    }
    tx.execute("DELETE FROM gcp_workflows_steps WHERE execution=?", [x.seq])?;
    Ok(empty())
}

fn steps(tx: &Connection, of: (&str, &str, &str)) -> Result<Vec<(i64, Value)>> {
    store::history(tx, &store::execution(tx, of, false)?)
}

fn list_steps(tx: &Connection, call: &Checked<'_>, of: (&str, &str, &str)) -> Result<Value> {
    let all = steps(tx, of)?;
    let count = all.len();
    let mut reply = front::list(
        &call.query,
        "stepEntries",
        MOST_STEPS,
        all,
        |(number, _)| format!("{number:010}"),
        |(_, step)| step.clone(),
    )?;
    if count > 0 {
        reply["totalSize"] = count.into();
    }
    Ok(reply)
}

fn step(tx: &Connection, of: (&str, &str, &str), id: &str) -> Result<Value> {
    steps(tx, of)?
        .into_iter()
        .find_map(|(number, step)| (number.to_string() == id).then_some(step))
        .ok_or_else(|| {
            missing(format!(
                "The execution has no step entry {id} in its history."
            ))
        })
}

// What Eventarc needs.

/// Whether there is a workflow.
pub fn exists(tx: &Connection, location: &str, workflow: &str) -> Result<bool> {
    Ok(tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_workflows WHERE project=? AND location=? AND id=?)",
        [PROJECT.get(), location, workflow],
        |r| r.get(0),
    )?)
}

/// Creates an execution with the event, a JSON text, as its argument. The
/// caller calls notify when tx is committed.
pub fn start(
    tx: &Transaction<'_>,
    host: &dyn Host,
    location: &str,
    workflow: &str,
    argument: &str,
) -> Result<()> {
    let new = store::New {
        argument,
        ..Default::default()
    };
    store::start(tx, host, location, workflow, &new).map(|_| ())
}

/// Tells the worker that there may be an execution to run.
pub fn notify() {
    BELL.ring();
}
