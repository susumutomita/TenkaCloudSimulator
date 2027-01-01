//! The jobs in the store, and the methods that launch, show and cancel them.
//! A job without an end is what is left to run, so accepted work survives a
//! stop of the program.
use super::worker::{BELL, RUNS};
use super::{Call, REGIONS, message};
use crate::front::{Result, exhausted, exists, missing, one, precondition, wrong};
use crate::message::{Fields, Kind};
use crate::{PROJECT, moment, rest};
use rusqlite::{Connection, OptionalExtension, Row, ToSql, Transaction, params};
use serde_json::{Map, Value, json};
use std::collections::BTreeMap;
use std::sync::LazyLock;
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::dataflow::{
    Filter, IMPORTANCES, Job, Spec, State,
    wordcount::{Location, Pattern},
};
use tenka_sim_wire::google_azure_json::{Protocol, Shape};

/// The bytes of a gs:// path of a launch.
const MAX_PATH: usize = 1200;
/// The stored jobs of the project.
const MAX_JOBS: i64 = 100;
/// The documented quota of concurrent jobs per project.
const MAX_ACTIVE: i64 = 25;

/// A time in microseconds, with all of their digits.
pub fn stamp(host: &dyn Host) -> String {
    let mut text = moment::sortable(host.unix_nanos());
    text.truncate("2006-01-02T15:04:05.000000".len());
    text + "Z"
}

const SUMMARY: &str = "SELECT seq,location,id,name,state,created,updated,started,ended,attempts";

fn summary(row: &Row<'_>) -> rusqlite::Result<Job> {
    let state: String = row.get(4)?;
    Ok(Job {
        seq: row.get(0)?,
        location: row.get(1)?,
        id: row.get(2)?,
        name: row.get(3)?,
        state: State::named(&state).ok_or(rusqlite::Error::InvalidQuery)?,
        created: row.get(5)?,
        updated: row.get(6)?,
        started: row.get(7)?,
        ended: row.get(8)?,
        attempts: row.get(9)?,
        ..Job::default()
    })
}

/// Reads the one job that the condition selects, and whether its documents are
/// whole. Without them it has only its summary.
pub fn load(
    tx: &Transaction<'_>,
    condition: &str,
    values: &[&dyn ToSql],
) -> Result<Option<(Job, bool)>> {
    let found = tx
        .query_row(
            &format!("{SUMMARY},spec,messages,metrics FROM gcp_dataflow_jobs WHERE {condition}"),
            values,
            |row| {
                let documents: [String; 3] = [row.get(10)?, row.get(11)?, row.get(12)?];
                Ok((summary(row)?, documents))
            },
        )
        .optional()?;
    let Some((mut job, [spec, messages, metrics])) = found else {
        return Ok(None);
    };
    let read = (
        serde_json::from_str(&spec),
        serde_json::from_str(&messages),
        serde_json::from_str(&metrics),
    );
    let (Ok(spec), Ok(messages), Ok(metrics)) = read else {
        return Ok(Some((job, false)));
    };
    (job.spec, job.messages, job.metrics) = (spec, messages, metrics);
    Ok(Some((job, true)))
}

/// Stores what changes in a job.
pub fn store(tx: &Transaction<'_>, job: &Job) -> Result<()> {
    one(tx.execute(
        "UPDATE gcp_dataflow_jobs SET state=?,updated=?,started=?,ended=?,attempts=?,messages=?,metrics=? WHERE seq=?",
        params![
            job.state.name(),
            job.updated,
            job.started,
            job.ended,
            job.attempts,
            rest::go_json(&job.messages)?,
            rest::go_json(&job.metrics)?,
            job.seq
        ],
    )?)
}

/// Stores an accepted job. It refuses the name of an active job in the
/// location: a success would claim a run that never starts.
fn insert(
    tx: &Transaction<'_>,
    host: &dyn Host,
    location: &str,
    name: &str,
    spec: Spec,
) -> Result<Job> {
    let active: Option<(String, String)> = tx
        .query_row(
            "SELECT id,state FROM gcp_dataflow_jobs WHERE project=? AND location=? AND name=? AND ended=''",
            [PROJECT.get(), location, name],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?;
    if let Some((id, state)) = active {
        return Err(exists(format!(
            "The workflow could not be created. Causes: There is already an active job named {name} in {location}, with the ID {id} and the state JOB_STATE_{state}. If you want to submit a second job, try again by setting a different name."
        )));
    }
    let (stored, unfinished): (i64, i64) = tx.query_row(
        "SELECT count(*),coalesce(sum(ended=''),0) FROM gcp_dataflow_jobs WHERE project=?",
        [PROJECT.get()],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if unfinished >= MAX_ACTIVE {
        return Err(exhausted(format!(
            "The project already has {MAX_ACTIVE} active jobs, the most that can be active at once."
        )));
    }
    tx.execute(
        "DELETE FROM gcp_dataflow_jobs WHERE seq IN (SELECT seq FROM gcp_dataflow_jobs WHERE project=? AND ended<>'' ORDER BY ended,seq LIMIT ?)",
        params![PROJECT, (stored - MAX_JOBS + 1).max(0)],
    )?;
    let nanos = host.unix_nanos();
    let mut random = [0; 8];
    host.random(&mut random)?;
    let second = moment::seconds(nanos).replace(['T', ':'], "_");
    let id = format!(
        "{}-{:09}{:010}",
        second.trim_end_matches('Z'),
        nanos.rem_euclid(moment::SECOND),
        u64::from_le_bytes(random) % 10_000_000_000
    );
    let mut job = Job::accepted(&stamp(host), id, location, name, spec);
    job.seq = tx.query_row(
        "INSERT INTO gcp_dataflow_jobs(project,location,id,name,state,created,updated,spec) VALUES(?,?,?,?,?,?,?,?) RETURNING seq",
        params![PROJECT, location, job.id, name, job.state.name(), job.created, job.updated, rest::go_json(&job.spec)?],
        |r| r.get(0),
    )?;
    store(tx, &job)?;
    Ok(job)
}

const LABEL_KEY: &str = r"^[\p{Ll}\p{Lo}][\p{Ll}\p{Lo}\p{N}_-]{0,62}$";
const LABEL_VALUE: &str = r"^[\p{Ll}\p{Lo}\p{N}_-]{0,63}$";

fn labels(raw: &str) -> std::result::Result<Value, String> {
    static RULES: LazyLock<Option<[regex::Regex; 2]>> = LazyLock::new(|| {
        let [key, value] = [LABEL_KEY, LABEL_VALUE].map(regex::Regex::new);
        Some([key.ok()?, value.ok()?])
    });
    let whole = Protocol::Google.object(
        format!("{{\"labels\":{raw}}}").as_bytes(),
        "",
        &[("labels", Shape::Map(&Shape::Text))],
    );
    let given = match whole {
        Ok(mut whole) => whole["labels"].take(),
        Err(_) => {
            return Err("Labels must be an object of texts without repeated keys.".into());
        }
    };
    let [key, value] = RULES.as_ref().ok_or("The labels cannot be checked.")?;
    let fits = |rule: &regex::Regex, text: &str| text.len() <= 128 && rule.is_match(text);
    let members = given.as_object().into_iter().flatten();
    if !members
        .clone()
        .all(|(k, v)| fits(key, k) && v.as_str().is_some_and(|v| fits(value, v)))
    {
        return Err(format!(
            "A label key must match {LABEL_KEY}, a label value {LABEL_VALUE}, each with at most 128 bytes."
        ));
    }
    if members.count() > 64 {
        return Err("A job has at most 64 labels.".into());
    }
    Ok(given)
}

/// The body of templates.launch and of templates.create, which share all but
/// the last three members.
const LAUNCH: Fields = &[
    ("jobName", Kind::Text),
    (
        "parameters",
        Kind::Object(&[("inputFile", Kind::Text), ("output", Kind::Text)]),
    ),
    (
        "environment",
        Kind::Object(&[
            ("tempLocation", Kind::Text),
            ("additionalUserLabels", Kind::Read(labels)),
            // gcloud sends these without a value.
            ("enableStreamingEngine", Kind::Flag),
            ("additionalExperiments", Kind::List(&Kind::Text)),
            ("additionalPipelineOptions", Kind::List(&Kind::Text)),
        ]),
    ),
    ("update", Kind::Flag),   // of launch
    ("gcsPath", Kind::Text),  // of create
    ("location", Kind::Text), // of create
];

const WHY: &str = "a job of the simulator is made of jobName, the parameters inputFile and output, and tempLocation and additionalUserLabels of environment. It has no worker VM, network or service account to configure.";

/// Reads a message of the API. An empty body is not one.
fn decode(body: &[u8], name: &str, why: &str, fields: Fields) -> Result<Map<String, Value>> {
    let body = if body.is_empty() { b" " } else { body };
    Ok(message::decode(body, name, why, fields)?)
}

fn text<'a>(given: &'a Map<String, Value>, member: &str) -> &'a str {
    given.get(member).and_then(Value::as_str).unwrap_or("")
}

pub fn launch(db: &mut Connection, host: &dyn Host, call: &Call<'_>) -> Result<Value> {
    let given = decode(call.body, "LaunchTemplateParameters", WHY, LAUNCH)?;
    if given.contains_key("gcsPath") || given.contains_key("location") {
        return Err(wrong(
            "templates.launch takes gcsPath from the query and the location from the path.",
        ));
    }
    if given.get("update") == Some(&Value::Bool(true)) {
        return Err(wrong(
            "Only a streaming job can be updated, and Word_Count is a batch template.",
        ));
    }
    if call
        .query
        .keys()
        .any(|name| name.starts_with("dynamicTemplate."))
    {
        return Err(wrong(
            "A dynamic template needs a template file with a job graph, which the simulator does not run. Use gcsPath.",
        ));
    }
    let dry = match call.first("validateOnly") {
        "" | "0" | "f" | "F" | "false" | "FALSE" | "False" => false,
        "1" | "t" | "T" | "true" | "TRUE" | "True" => true,
        _ => return Err(wrong("validateOnly must be true or false.")),
    };
    let spec = spec(call.first("gcsPath"), &given)?;
    if dry {
        return Ok(json!({}));
    }
    Ok(json!({"job": accept(db, host, call, text(&given, "jobName"), spec)?}))
}

pub fn create(db: &mut Connection, host: &dyn Host, call: &Call<'_>) -> Result<Value> {
    let given = decode(call.body, "CreateJobFromTemplateRequest", WHY, LAUNCH)?;
    if given.contains_key("update") {
        return Err(wrong("CreateJobFromTemplateRequest has no member update."));
    }
    if !given.contains_key("gcsPath") {
        return Err(wrong("gcsPath is required."));
    }
    if !["", &call.location].contains(&text(&given, "location")) {
        return Err(wrong(
            "The location of the body differs from that of the path.",
        ));
    }
    let spec = spec(text(&given, "gcsPath"), &given)?;
    accept(db, host, call, text(&given, "jobName"), spec)
}

/// Whether the path names the template that is built in, of any region or of a
/// simulated one.
fn is_word_count(path: &str) -> bool {
    path.strip_prefix("gs://dataflow-templates")
        .and_then(|rest| rest.strip_suffix("/latest/Word_Count"))
        .is_some_and(|place| {
            let region = place.strip_prefix('-');
            place.is_empty() || region.is_some_and(|region| REGIONS.contains(&region))
        })
}

fn is_job_name(name: &str) -> bool {
    let edge = |c: char| c.is_ascii_lowercase() || c.is_ascii_digit();
    (1..=1024).contains(&name.len())
        && name.starts_with(|c: char| c.is_ascii_lowercase())
        && name.ends_with(edge)
        && name.chars().all(|c| edge(c) || c == '-')
}

/// Checks a launch. Whether the input exists shows only when the job runs,
/// because the template reads its parameters then.
fn spec(template: &str, given: &Map<String, Value>) -> Result<Spec> {
    if !is_word_count(template) {
        return Err(wrong(
            "gcsPath must be gs://dataflow-templates/latest/Word_Count or gs://dataflow-templates-REGION/latest/Word_Count with a simulated region. The simulator has the pipeline of this template built in and runs no template file.",
        ));
    }
    if !is_job_name(text(given, "jobName")) {
        return Err(wrong(
            "jobName must match [a-z]([-a-z0-9]{0,1022}[a-z0-9])?.",
        ));
    }
    let empty = Map::new();
    let part = |name| given.get(name).and_then(Value::as_object).unwrap_or(&empty);
    let (parameters, environment) = (part("parameters"), part("environment"));
    let labels = environment.get("additionalUserLabels");
    let labels: Option<BTreeMap<String, String>> =
        labels.cloned().map(serde_json::from_value).transpose()?;
    let spec = Spec {
        template: template.into(),
        input_file: text(parameters, "inputFile").into(),
        output: text(parameters, "output").into(),
        temp_location: text(environment, "tempLocation").into(),
        labels: labels.unwrap_or_default(),
    };
    let object = |path| {
        Location::read(path)
            .map(|location| location.object)
            .filter(|object| !object.is_empty())
    };
    let Some(input) = object(&spec.input_file).filter(|object| !object.contains('\\')) else {
        return Err(wrong(
            "The parameter inputFile must be gs://BUCKET/PATTERN without a backslash.",
        ));
    };
    if object(&spec.output).is_none() {
        return Err(wrong("The parameter output must be gs://BUCKET/PREFIX."));
    }
    if !spec.temp_location.is_empty() && Location::read(&spec.temp_location).is_none() {
        return Err(wrong("environment.tempLocation must be a gs:// path."));
    }
    let paths = [&spec.input_file, &spec.output, &spec.temp_location];
    if paths.iter().any(|path| path.len() > MAX_PATH) {
        return Err(wrong(format!(
            "A gs:// path has at most {MAX_PATH} bytes in the simulator."
        )));
    }
    let set = |name: &str| match environment.get(name) {
        Some(Value::Array(items)) => !items.is_empty(),
        other => other == Some(&Value::Bool(true)),
    };
    if set("enableStreamingEngine")
        || set("additionalExperiments")
        || set("additionalPipelineOptions")
    {
        return Err(wrong(format!(
            "environment has a setting that is not supported: {WHY}"
        )));
    }
    if Pattern::read(input).is_none() {
        return Err(wrong("The parameter inputFile is not a valid pattern."));
    }
    Ok(spec)
}

/// Stores a job and wakes the worker.
fn accept(
    db: &mut Connection,
    host: &dyn Host,
    call: &Call<'_>,
    name: &str,
    spec: Spec,
) -> Result<Value> {
    let tx = db.transaction()?;
    let job = insert(&tx, host, &call.location, name, spec)?;
    tx.commit()?;
    BELL.ring();
    Ok(resource(&job, true))
}

/// The Job that the API returns.
fn resource(job: &Job, full: bool) -> Value {
    let mut reply = json!({
        "id": job.id, "projectId": PROJECT, "name": job.name, "type": "JOB_TYPE_BATCH",
        "currentState": format!("JOB_STATE_{}", job.state.name()), "currentStateTime": job.updated,
        "createTime": job.created, "location": job.location,
    });
    if !job.started.is_empty() {
        reply["startTime"] = job.started.as_str().into();
    }
    if matches!(job.state, State::Cancelling | State::Cancelled) {
        reply["requestedState"] = "JOB_STATE_CANCELLED".into();
    }
    if full {
        let spec = &job.spec;
        let mut options = json!({"templateLocation": spec.template, "inputFile": spec.input_file, "output": spec.output});
        if !spec.temp_location.is_empty() {
            options["tempLocation"] = spec.temp_location.as_str().into();
        }
        reply["environment"] = json!({"sdkPipelineOptions": {"options": options}});
        if !spec.labels.is_empty() {
            reply["labels"] = json!(spec.labels);
        }
    }
    reply
}

const VIEWS: [&str; 4] = [
    "JOB_VIEW_UNKNOWN",
    "JOB_VIEW_SUMMARY",
    "JOB_VIEW_ALL",
    "JOB_VIEW_DESCRIPTION",
];

/// Lists summaries, which are all that the list methods return.
pub fn list(db: &mut Connection, _: &dyn Host, call: &Call<'_>) -> Result<Value> {
    let chosen = call.choice("filter", &Filter::NAMES)?;
    let filter = Filter::ALL[chosen];
    call.choice("view", &VIEWS)?;
    let name = call.first("name");
    if !name.is_empty() && call.location.is_empty() {
        return Err(wrong("jobs:aggregated does not filter by name."));
    }
    let mut jobs: Vec<Job> = db
        .prepare(&format!("{SUMMARY} FROM gcp_dataflow_jobs WHERE project=?"))?
        .query_map([PROJECT.get()], summary)?
        .collect::<rusqlite::Result<_>>()?;
    jobs.retain(|job| {
        (call.location.is_empty() || job.location == call.location)
            && (name.is_empty() || job.name == name)
            && filter.takes(job)
    });
    jobs.sort_by_cached_key(|job| std::cmp::Reverse(filter.key(job)));
    let list = format!(
        "jobs \"{}\" {chosen} {}",
        call.location,
        message::quoted(name, usize::MAX)
    );
    let (jobs, next) = call.page(&list, jobs, |key, last| key < last, |job| filter.key(job))?;
    let mut reply = json!({});
    if let Some(next) = next {
        reply["nextPageToken"] = next.into();
    }
    if !jobs.is_empty() {
        reply["jobs"] = jobs.iter().map(|job| resource(job, false)).collect();
    }
    Ok(reply)
}

/// The job of the request.
fn wanted(tx: &Transaction<'_>, call: &Call<'_>) -> Result<Job> {
    let found = load(
        tx,
        "project=? AND location=? AND id=?",
        &[&PROJECT.get(), &call.location, &call.id],
    )?;
    match found {
        Some((job, true)) => Ok(job),
        Some(_) => Err("the stored job is damaged".into()),
        None => Err(missing(format!(
            "There is no job {} in {}.",
            message::quoted(&call.id, 64),
            call.location
        ))),
    }
}

pub fn get(db: &mut Connection, _: &dyn Host, call: &Call<'_>) -> Result<Value> {
    let view = call.choice("view", &VIEWS)?;
    let job = wanted(&db.transaction()?, call)?;
    Ok(resource(&job, VIEWS[view] != "JOB_VIEW_SUMMARY"))
}

/// Cancels a job. A queued job ends at once; the worker ends a running one,
/// which then writes nothing.
pub fn update(db: &mut Connection, host: &dyn Host, call: &Call<'_>) -> Result<Value> {
    if call.query.contains_key("updateMask") {
        return Err(wrong(
            "updateMask changes the settings of a streaming job. The simulator changes only requestedState, which takes no mask.",
        ));
    }
    let given = decode(
        call.body,
        "Job",
        "jobs.update of the simulator changes only requestedState.",
        &[("requestedState", Kind::Text)],
    )?;
    if text(&given, "requestedState") != "JOB_STATE_CANCELLED" {
        return Err(wrong(
            "requestedState must be JOB_STATE_CANCELLED. Only a streaming job can be drained, and Word_Count is a batch template.",
        ));
    }
    let tx = db.transaction()?;
    let mut job = wanted(&tx, call)?;
    if job.cancel(&stamp(host)).map_err(precondition)? {
        store(&tx, &job)?;
    }
    tx.commit()?;
    RUNS.stop(&job.id);
    Ok(resource(&job, true))
}

/// The moment of a stored time, for a comparison with the times of a request.
fn instant(stored: &str) -> i128 {
    moment::parse(stored).unwrap_or_default()
}

pub fn messages(db: &mut Connection, _: &dyn Host, call: &Call<'_>) -> Result<Value> {
    let least = call.choice("minimumImportance", &IMPORTANCES)?;
    let (from, to) = (call.moment("startTime")?, call.moment("endTime")?);
    let mut job = wanted(&db.transaction()?, call)?;
    job.messages.retain(|message| {
        let at = instant(&message.time);
        let level = IMPORTANCES
            .iter()
            .position(|name| *name == message.message_importance);
        level.is_some_and(|level| level >= least)
            && from.is_none_or(|from| at >= from)
            && to.is_none_or(|to| at < to)
    });
    let list = format!("messages {} {least} {from:?} {to:?}", job.id);
    let (messages, next) = call.page(
        &list,
        job.messages,
        |key, last| key > last,
        |m| m.id.clone(),
    )?;
    let mut reply = json!({"jobMessages": messages});
    if let Some(next) = next {
        reply["nextPageToken"] = next.into();
    }
    Ok(reply)
}

/// The counters of a job that is done. Another job has none.
pub fn metrics(db: &mut Connection, host: &dyn Host, call: &Call<'_>) -> Result<Value> {
    let from = call.moment("startTime")?;
    let mut job = wanted(&db.transaction()?, call)?;
    job.metrics
        .retain(|metric| from.is_none_or(|from| instant(&metric.update_time) >= from));
    let time = if job.ended.is_empty() {
        stamp(host)
    } else {
        job.ended
    };
    Ok(json!({"metricTime": time, "metrics": job.metrics}))
}
