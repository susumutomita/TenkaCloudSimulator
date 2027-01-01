//! The native Cloud Profiler v2 API of the local project.
use crate::front::{
    Fault, Result, Values, blank, exhausted, fault, first, missing, one, parameters, plain,
    unserved, wrong,
};
use crate::{OWNER, PROJECT};
use crate::{message, moment};
use base64::{
    Engine,
    engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD},
};
use http::{HeaderValue, Method, Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value, json};
use std::collections::BTreeMap;
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::profiler as rules;
use tenka_sim_wire::{
    google_azure_json::{Protocol, Shape},
    local::valid_unicode_escapes,
};
mod pprof;

const MAX_BODY: usize = 1536 << 10;
const MAX_PROFILES: i64 = 1024;
const MAX_STORED: i64 = 64 << 20;
const MAX_PAGE: usize = 4 << 20;
const PAGE_LIMIT: i64 = 1000;
const HOUR_MS: i64 = 3_600_000;

pub fn owns(path: &str) -> bool {
    path.starts_with("/cloudprofiler/")
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "console": true, "project": PROJECT,
        "endpoint": "/_simulator/providers/gcp/cloudprofiler/v2",
        "methods": ["create", "createOffline", "list", "patch"],
        "reference": "/_simulator/docs/gcp-profiler.html",
    })))
}

fn denied(permission: &str) -> Fault {
    fault(
        403,
        "PERMISSION_DENIED",
        format!("Permission '{permission}' denied on the project (or it may not exist)."),
    )
}

/// An error of the rules, or the delay until the next session of an agent.
enum Refused {
    Fault(Fault),
    Aborted(i64),
}
impl<E: Into<Fault>> From<E> for Refused {
    fn from(error: E) -> Self {
        Self::Fault(error.into())
    }
}

fn refused(error: rules::Error, permission: &str) -> Refused {
    match error {
        rules::Error::Invalid(message) => wrong(message).into(),
        rules::Error::Denied => denied(permission).into(),
        rules::Error::Aborted { retry_ms } => Refused::Aborted(retry_ms),
    }
}

/// The identity of a deployment is this form of it in JSON.
#[derive(Serialize, Deserialize, Clone, PartialEq)]
struct Deployment {
    #[serde(rename = "projectId")]
    project: String,
    target: String,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    labels: BTreeMap<String, String>,
}

impl Deployment {
    fn rule(&self) -> rules::Deployment<'_> {
        rules::Deployment {
            project: &self.project,
            target: &self.target,
            labels: &self.labels,
        }
    }
}

const TEXTS: Shape<'static> = Shape::Map(&Shape::Text);
const DEPLOYMENT: Shape<'static> = Shape::Object(&[
    ("projectId", Shape::Text),
    ("target", Shape::Text),
    ("labels", TEXTS),
]);

fn object(raw: &[u8], fields: &[(&str, Shape<'_>)]) -> Result<Value> {
    let bad = || wrong("Supply one JSON object with the documented members of this method.");
    if std::str::from_utf8(raw).is_err() || !valid_unicode_escapes(raw) {
        return Err(bad());
    }
    Protocol::Google
        .object(raw, "request", fields)
        .map_err(|_| bad())
}

fn text(object: &Value, member: &str) -> String {
    object[member].as_str().unwrap_or("").into()
}

fn labels(object: &Value) -> BTreeMap<String, String> {
    object["labels"]
        .as_object()
        .into_iter()
        .flatten()
        .map(|(k, v)| (k.clone(), v.as_str().unwrap_or("").into()))
        .collect()
}

fn deployment(object: &Value) -> Option<Deployment> {
    let given = object["deployment"].as_object()?;
    let given = Value::Object(given.clone());
    Some(Deployment {
        project: text(&given, "projectId"),
        target: text(&given, "target"),
        labels: labels(&given),
    })
}

struct Profile {
    name: String,
    kind: String,
    deployment: Option<Deployment>,
    duration: String,
    content: Vec<u8>,
    labels: BTreeMap<String, String>,
}

/// A duration in whole and fractional seconds as the service writes it.
fn duration(raw: &str) -> Option<String> {
    let body = raw.strip_suffix('s')?;
    let (whole, part) = body.split_once('.').unwrap_or((body, "0"));
    let digits = |s: &str| !s.is_empty() && s.bytes().all(|b| b.is_ascii_digit());
    if !digits(whole) || !digits(part) || part.len() > 9 {
        return None;
    }
    let seconds: i64 = whole.parse().ok()?;
    let part: i64 = format!("{part:0<9}").parse().ok()?;
    let nanos = seconds.checked_mul(1_000_000_000)?.checked_add(part)?;
    Some(message::seconds_text(nanos))
}

fn decode(raw: &[u8]) -> std::result::Result<Profile, Refused> {
    let given = object(
        raw,
        &[
            ("name", Shape::Text),
            ("profileType", Shape::Text),
            ("deployment", DEPLOYMENT),
            ("duration", Shape::Text),
            ("profileBytes", Shape::Text),
            ("labels", TEXTS),
            ("startTime", Shape::Text),
        ],
    )?;
    let content =
        message::bytes(given["profileBytes"].as_str().unwrap_or("")).ok_or_else(|| {
            wrong("Supply one JSON object with the documented members of this method.")
        })?;
    let mut profile = Profile {
        name: text(&given, "name"),
        kind: text(&given, "profileType"),
        deployment: deployment(&given),
        duration: text(&given, "duration"),
        content,
        labels: labels(&given),
    };
    if profile.kind == "PROFILE_TYPE_UNSPECIFIED" {
        profile.kind.clear();
    }
    if !profile.duration.is_empty() {
        profile.duration = duration(&profile.duration).ok_or_else(|| {
            wrong("A duration is a number of seconds with at most nine fractional digits, such as 10s.")
        })?;
    }
    rules::check_labels(&profile.labels).map_err(|e| refused(e, ""))?;
    Ok(profile)
}

fn is_type(kind: &str) -> bool {
    matches!(
        kind,
        "CPU" | "WALL" | "HEAP" | "THREADS" | "CONTENTION" | "PEAK_HEAP" | "HEAP_ALLOC"
    )
}

fn name(id: &str) -> String {
    format!("projects/{PROJECT}/profiles/{id}")
}

/// The answer leaves out the input-only members, and startTime, which only a
/// list shows.
fn written(id: &str, kind: &str, deployment: &Deployment, duration: &str) -> Result<Value> {
    let mut reply = json!({"name": name(id), "profileType": kind, "deployment": deployment});
    if !duration.is_empty() {
        reply["duration"] = duration.into();
    }
    Ok(reply)
}

/// Removes what has expired, so that no method sees an old profile or an
/// abandoned session.
fn expire(tx: &Transaction<'_>, now: i64) -> Result<()> {
    tx.execute(
        "DELETE FROM gcp_profiler_profiles WHERE project=? AND (created<=? OR content IS NULL AND created<=?)",
        params![PROJECT, now - 30 * 24 * HOUR_MS, now - HOUR_MS],
    )?;
    Ok(())
}

fn capacity(tx: &Transaction<'_>) -> Result<()> {
    let (count, size): (i64, i64) = tx.query_row(
        "SELECT count(*), coalesce(sum(length(content)),0) FROM gcp_profiler_profiles WHERE project=?",
        [PROJECT.get()],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if count > MAX_PROFILES || size > MAX_STORED {
        return Err(exhausted("Local profile storage is full."));
    }
    Ok(())
}

/// The collection time in the profile, or the time of creation: agents such as
/// that of Python do not write one.
fn start(recorded: i64, created: i128) -> String {
    moment::sortable(if recorded > 0 {
        recorded.into()
    } else {
        created
    })
}

struct New<'a> {
    kind: &'a str,
    deployment: &'a Deployment,
    duration: &'a str,
    labels: &'a BTreeMap<String, String>,
    /// The start and the content, which an online session gets later.
    content: Option<(String, &'a [u8])>,
}

fn insert(tx: &Transaction<'_>, host: &dyn Host, new: &New<'_>, now: i64) -> Result<Value> {
    let id = tenka_sim_core::id::random_text(host)?;
    one(tx.execute(
        "INSERT INTO gcp_profiler_profiles(project,id,created,online,type,deployment,duration,labels,start_time,content)
         VALUES(?,?,?,?,?,?,?,?,?,?)",
        params![
            PROJECT, id, now, new.content.is_none(), new.kind,
            serde_json::to_string(new.deployment)?, new.duration, serde_json::to_string(new.labels)?,
            new.content.as_ref().map(|c| &c.0), new.content.as_ref().map(|c| c.1),
        ],
    )?)?;
    capacity(tx)?;
    written(&id, new.kind, new.deployment, new.duration)
}

fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    body: &[u8],
    permission: &str,
    now: i64,
) -> std::result::Result<Value, Refused> {
    let given = object(
        body,
        &[
            ("deployment", DEPLOYMENT),
            ("profileType", Shape::List(&Shape::Text)),
        ],
    )?;
    let kinds: Vec<&str> = given["profileType"]
        .as_array()
        .into_iter()
        .flatten()
        .map(|v| v.as_str().unwrap_or(""))
        .collect();
    let deployment = deployment(&given);
    let rule = deployment.as_ref().map(Deployment::rule);
    let request = rules::Request::create(&kinds, rule.as_ref(), PROJECT.get())
        .map_err(|e| refused(e, permission))?;
    let deployment = deployment
        .as_ref()
        .ok_or_else(|| Fault::from("an admitted request without a deployment"))?;
    let key = serde_json::to_string(deployment).map_err(Fault::from)?;
    let latest: Vec<(String, i64)> = tx
        .prepare("SELECT type,max(created) FROM gcp_profiler_profiles WHERE project=? AND deployment=? AND online=1 GROUP BY type")
        .and_then(|mut s| {
            s.query_map([PROJECT.get(), &key], |r| Ok((r.get(0)?, r.get(1)?)))?
                .collect()
        })
        .map_err(Fault::from)?;
    let latest = latest.iter().map(|(t, n)| (t.as_str(), *n)).collect();
    let session = request
        .next_session(now, &latest)
        .map_err(|e| refused(e, permission))?;
    let new = New {
        kind: session.profile_type,
        deployment,
        duration: &format!("{}s", session.duration_seconds),
        labels: &BTreeMap::new(),
        content: None,
    };
    Ok(insert(tx, host, &new, now)?)
}

fn offline(
    tx: &Transaction<'_>,
    host: &dyn Host,
    body: &[u8],
    permission: &str,
    now: i128,
) -> std::result::Result<Value, Refused> {
    let given = decode(body)?;
    if !is_type(&given.kind) {
        return Err(wrong("An offline profile needs a profileType.").into());
    }
    let rule = given.deployment.as_ref().map(Deployment::rule);
    rules::admit(rule.as_ref(), PROJECT.get()).map_err(|e| refused(e, permission))?;
    let recorded = pprof::recorded(&given.content).map_err(wrong)?;
    let deployment = given
        .deployment
        .as_ref()
        .ok_or_else(|| Fault::from("an admitted profile without a deployment"))?;
    let new = New {
        kind: &given.kind,
        deployment,
        duration: &given.duration,
        labels: &given.labels,
        content: Some((start(recorded, now), &given.content)),
    };
    Ok(insert(tx, host, &new, millis(now))?)
}

fn millis(nanos: i128) -> i64 {
    nanos.div_euclid(1_000_000) as i64
}

fn patch(
    tx: &Transaction<'_>,
    id: &str,
    values: &Values,
    body: &[u8],
) -> std::result::Result<Value, Refused> {
    let given = decode(body)?;
    if !given.name.is_empty() && given.name != name(id) {
        return Err(wrong("The profile name must match the path.").into());
    }
    let mask = first(values, "updateMask");
    let mut set_content = mask.is_empty();
    let mut set_labels = mask.is_empty();
    for path in mask.split(',').filter(|_| !mask.is_empty()) {
        match path {
            "profileBytes" | "profile_bytes" => set_content = true,
            "labels" => set_labels = true,
            _ => return Err(wrong("Only profileBytes and labels can be updated.").into()),
        }
    }
    let mut recorded = 0;
    if set_content {
        recorded = pprof::recorded(&given.content).map_err(wrong)?;
    }
    let (online, kind, saved, duration, created): (bool, String, String, String, i64) = tx
        .query_row(
            "SELECT online,type,deployment,duration,created FROM gcp_profiler_profiles WHERE project=? AND id=?",
            [PROJECT.get(), id],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?, r.get(4)?)),
        )
        .optional()
        .map_err(Fault::from)?
        .ok_or_else(|| missing("Profile not found."))?;
    if !online {
        return Err(crate::front::precondition(
            "Only a profile created in the online mode can be updated.",
        )
        .into());
    }
    let saved: Deployment = serde_json::from_str(&saved).map_err(Fault::from)?;
    // Agents send the whole profile back. Only two members of it can change.
    let same = (given.kind.is_empty() || given.kind == kind)
        && (given.duration.is_empty() || given.duration == duration)
        && given.deployment.as_ref().is_none_or(|d| *d == saved);
    if mask.is_empty() && !same {
        return Err(wrong("Only profileBytes and labels can be updated.").into());
    }
    if set_content {
        one(tx
            .execute(
                "UPDATE gcp_profiler_profiles SET content=?, start_time=? WHERE project=? AND id=?",
                params![
                    given.content,
                    start(recorded, i128::from(created) * 1_000_000),
                    PROJECT,
                    id
                ],
            )
            .map_err(Fault::from)?)?;
    }
    if set_labels {
        let labels = serde_json::to_string(&given.labels).map_err(Fault::from)?;
        one(tx
            .execute(
                "UPDATE gcp_profiler_profiles SET labels=? WHERE project=? AND id=?",
                [&labels, PROJECT.get(), id],
            )
            .map_err(Fault::from)?)?;
    }
    capacity(tx)?;
    Ok(written(id, &kind, &saved, &duration)?)
}

/// The last profile of a page. It is only a position in the caller's own
/// project, so it has no signature and survives a restart.
#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Position {
    project: &'static str,
    page_size: i64,
    start: String,
    sequence: i64,
}

fn resume(token: &str, size: i64) -> Option<Position> {
    let raw = URL_SAFE_NO_PAD.decode(token).ok()?;
    let last = Protocol::Google
        .object(
            &raw,
            "token",
            &[
                ("Project", Shape::Text),
                ("PageSize", Shape::Integer),
                ("Start", Shape::Text),
                ("Sequence", Shape::Integer),
            ],
        )
        .ok()?;
    let start = text(&last, "Start");
    let sequence = last["Sequence"].as_i64().filter(|n| *n > 0)?;
    let is_time = start.len() == 30 && moment::parse(&start).is_some() && start.ends_with('Z');
    (is_time && last["Project"] == *PROJECT && last["PageSize"] == size).then_some(Position {
        project: PROJECT.get(),
        page_size: size,
        start,
        sequence,
    })
}

fn list(tx: &Transaction<'_>, values: &Values) -> Result<Value> {
    let mut size = 0;
    let given = first(values, "pageSize");
    if !given.is_empty() {
        size = given
            .parse::<i32>()
            .ok()
            .filter(|n| *n >= 0)
            .ok_or_else(|| wrong("Invalid pageSize."))?
            .into();
    }
    if size == 0 || size > PAGE_LIMIT {
        size = PAGE_LIMIT;
    }
    let token = first(values, "pageToken");
    let mut position = if token.is_empty() {
        // The first page starts after every year that can be stored.
        Position {
            project: PROJECT.get(),
            page_size: size,
            start: "9999".into(),
            sequence: i64::MAX,
        }
    } else {
        resume(token, size)
            .ok_or_else(|| wrong("The page token does not belong to this list request."))?
    };
    let mut statement = tx.prepare(
        "SELECT sequence,id,type,deployment,duration,labels,start_time,content FROM gcp_profiler_profiles
         WHERE project=? AND start_time IS NOT NULL AND (start_time,sequence)<(?,?) ORDER BY start_time DESC, sequence DESC LIMIT ?",
    )?;
    let mut rows = statement.query(params![
        PROJECT,
        position.start,
        position.sequence,
        size + 1
    ])?;
    let mut profiles = Vec::new();
    let mut bytes = 0;
    let mut reply = Map::new();
    while let Some(row) = rows.next()? {
        let content: Vec<u8> = row.get(7)?;
        bytes += content.len();
        if profiles.len() as i64 == size || !profiles.is_empty() && bytes > MAX_PAGE {
            let token = URL_SAFE_NO_PAD.encode(serde_json::to_vec(&position)?);
            reply.insert("nextPageToken".into(), token.into());
            break;
        }
        let deployment: Deployment = serde_json::from_str(&row.get::<_, String>(3)?)?;
        let mut profile = written(
            &row.get::<_, String>(1)?,
            &row.get::<_, String>(2)?,
            &deployment,
            &row.get::<_, String>(4)?,
        )?;
        let labels: Option<BTreeMap<String, String>> =
            serde_json::from_str(&row.get::<_, String>(5)?)?;
        if let Some(labels) = labels.filter(|l| !l.is_empty()) {
            profile["labels"] = json!(labels);
        }
        profile["profileBytes"] = STANDARD.encode(content).into();
        position.start = row.get(6)?;
        position.sequence = row.get(0)?;
        profile["startTime"] = position.start.clone().into();
        profiles.push(profile);
    }
    reply.insert("profiles".into(), profiles.into());
    Ok(Value::Object(reply))
}

fn answer(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
    permission: &mut &'static str,
) -> std::result::Result<Value, Refused> {
    let unknown = || unserved("Unsupported local Cloud Profiler method or path.");
    let parts: Vec<&str> = request.uri().path()[1..].split('/').collect();
    let ["cloudprofiler", "v2", "projects", project, rest @ ..] = parts.as_slice() else {
        return Err(unknown().into());
    };
    let own: &[&str];
    (*permission, own) = match (request.method().as_str(), rest) {
        ("POST", ["profiles" | "profiles:createOffline"]) => {
            ("cloudprofiler.profiles.create", &[][..])
        }
        ("GET", ["profiles"]) => (
            "cloudprofiler.profiles.list",
            &["pageSize", "pageToken"][..],
        ),
        ("PATCH", ["profiles", _]) => ("cloudprofiler.profiles.update", &["updateMask"][..]),
        _ => return Err(unknown().into()),
    };
    if subject != OWNER || *project != PROJECT {
        return Err(denied(permission).into());
    }
    let values = parameters(request.uri().query().unwrap_or(""))
        .ok_or_else(|| wrong("Malformed query parameters."))?;
    for (name, items) in &values {
        let system = name == "alt" && items[0] == "json"
            || name == "prettyPrint" && matches!(items[0].as_str(), "true" | "false");
        if items.len() != 1 || !system && !own.contains(&name.as_str()) {
            return Err(wrong("Unsupported or repeated query parameter.").into());
        }
    }
    let body = request.body();
    if body.len() > MAX_BODY {
        return Err(wrong("The request exceeds the local limit or could not be read.").into());
    }
    if request.method() == Method::GET {
        if !blank(body) {
            return Err(wrong("The request body must be empty.").into());
        }
    } else if !crate::rest::is_json(request.headers()) {
        return Err(wrong("Use application/json for the request body.").into());
    }
    let now = host.unix_nanos();
    let tx = db.transaction().map_err(Fault::from)?;
    expire(&tx, millis(now))?;
    let reply = match (request.method().as_str(), rest) {
        ("GET", _) => list(&tx, &values)?,
        ("PATCH", [_, id]) => patch(&tx, id, &values, body)?,
        (_, ["profiles"]) => create(&tx, host, body, permission, millis(now))?,
        _ => offline(&tx, host, body, permission, now)?,
    };
    tx.commit().map_err(Fault::from)?;
    Ok(reply)
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let mut permission = "";
    let answer = answer(db, host, subject, request, &mut permission);
    let broken = "The local profiler operation did not complete.";
    let mut response = match answer {
        Ok(body) => plain(Ok(body), broken),
        Err(Refused::Fault(fault)) => plain(Err(fault), broken),
        Err(Refused::Aborted(wait)) => {
            let delay = message::seconds_text(wait.saturating_mul(1_000_000));
            let body = json!({"error": {
                "code": 409, "status": "ABORTED",
                "message": format!("No profiling session is due for this deployment. Retry after {delay}."),
                "details": [{"@type": "type.googleapis.com/google.rpc.RetryInfo", "retryDelay": delay}],
            }});
            let mut response = plain(Ok(body), broken);
            *response.status_mut() = http::StatusCode::CONFLICT;
            response
        }
    };
    if !permission.is_empty() {
        response.headers_mut().insert(
            "x-simulator-gcp-permission",
            HeaderValue::from_static(permission),
        );
    }
    response
}
