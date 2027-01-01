//! The native Error Reporting v1beta1 API of the local project and the Cloud
//! Logging source log that it reports from.
use crate::front::{
    Fault, Result, Values, blank, empty, exhausted, fault, first, is_sealed, missing, one,
    parameters, plain, run_key, seal, unseal, unserved, wrong,
};
use crate::{OWNER, PROJECT};
use crate::{message::Members, moment};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use http::{Method, Request, Response};
use regex::Regex;
use rusqlite::{Connection, OptionalExtension, Transaction};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json, value::RawValue};
use sha2::{Digest, Sha256};
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::LazyLock,
};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::errorreporting as rules;
use tenka_sim_wire::local::valid_unicode_escapes;

const MAX_WIRE: usize = 32 << 10;
const MAX_LOGS: usize = 1024;
const DAY: i128 = 86_400 * moment::SECOND;
const LOGS_PATH: &str = "/logging/v2/entries:list";

pub fn owns(path: &str) -> bool {
    path == LOGS_PATH || path == "/clouderrorreporting" || path.starts_with("/clouderrorreporting/")
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "console": true, "project": PROJECT, "location": "global",
        "endpoint": "/_simulator/providers/gcp/clouderrorreporting/v1beta1",
        "sourceLogEndpoint": "/_simulator/providers/gcp/logging/v2/entries:list",
        "reference": "/_simulator/docs/gcp-error-reporting.html",
        "methods": ["events.report", "events.list", "groupStats.list", "groups.get", "groups.update", "deleteEvents"],
    })))
}

fn forbidden() -> Fault {
    fault(
        403,
        "PERMISSION_DENIED",
        "This operation requires the configured local project owner.",
    )
}

impl From<rules::Error> for Fault {
    fn from(error: rules::Error) -> Self {
        match error {
            rules::Error::Invalid(message) => wrong(message),
            rules::Error::Exhausted(message) => exhausted(message),
        }
    }
}

#[derive(Deserialize, Serialize, Clone, Default, PartialEq, Eq, PartialOrd, Ord)]
#[serde(default)]
struct ServiceContext {
    service: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    version: String,
}

fn is_zero(n: &i32) -> bool {
    *n == 0
}

#[derive(Deserialize, Serialize, Clone, Default)]
#[serde(default)]
struct Location {
    #[serde(rename = "functionName")]
    function: String,
    #[serde(rename = "filePath", skip_serializing_if = "String::is_empty")]
    file: String,
    #[serde(rename = "lineNumber", skip_serializing_if = "is_zero")]
    line: i32,
}

#[derive(Deserialize, Serialize, Clone, Default)]
#[serde(default)]
struct Context {
    #[serde(rename = "reportLocation")]
    location: Location,
    #[serde(skip_serializing_if = "String::is_empty")]
    user: String,
}

#[derive(Deserialize, Serialize, Clone, Default)]
#[serde(default)]
struct Event {
    #[serde(rename = "eventTime")]
    time: String,
    #[serde(rename = "serviceContext")]
    service: ServiceContext,
    message: String,
    context: Context,
}

#[derive(Deserialize, Serialize, Clone, Default)]
#[serde(default)]
struct Issue {
    url: String,
}

#[derive(Deserialize, Serialize, Clone, Default)]
#[serde(default)]
struct Group {
    name: String,
    #[serde(rename = "groupId")]
    id: String,
    #[serde(rename = "resolutionStatus")]
    status: String,
    #[serde(rename = "trackingIssues", skip_serializing_if = "Vec::is_empty")]
    issues: Vec<Issue>,
}

/// Refuses repeated members, nulls and members that the service does not read.
fn shape(raw: &[u8], kind: &str) -> Result<()> {
    if std::str::from_utf8(raw).is_err() || !valid_unicode_escapes(raw) {
        return Err(wrong("Use a valid UTF-8 JSON object."));
    }
    let root = serde_json::from_slice::<&RawValue>(raw)
        .map_err(|_| wrong("Use a valid UTF-8 JSON object."))?;
    members(root, kind)
}

fn members(raw: &RawValue, kind: &str) -> Result<()> {
    let Ok(Members(pairs)) = serde_json::from_str(raw.get()) else {
        return Err(wrong("Expected a JSON object."));
    };
    let names: &[&str] = match kind {
        "event" => &["eventTime", "serviceContext", "message", "context"],
        "serviceContext" => &["service", "version"],
        "context" => &["reportLocation", "user"],
        "reportLocation" => &["functionName", "filePath", "lineNumber"],
        "group" => &["name", "groupId", "resolutionStatus", "trackingIssues"],
        "trackingIssues" => &["url"],
        _ => &[
            "resourceNames",
            "filter",
            "orderBy",
            "pageSize",
            "pageToken",
        ],
    };
    let mut seen = BTreeSet::new();
    for (name, child) in &pairs {
        if !names.contains(&name.as_str()) || !seen.insert(name) {
            return Err(wrong("Unknown or repeated request field."));
        }
        if child.get() == "null" {
            return Err(wrong("Null or malformed request field."));
        }
        match name.as_str() {
            "serviceContext" | "context" | "reportLocation" => members(child, name)?,
            "trackingIssues" => {
                let issues = serde_json::from_str::<Vec<&RawValue>>(child.get())
                    .ok()
                    .filter(|list| list.len() <= 5)
                    .ok_or_else(|| wrong("Use up to five tracking issues."))?;
                for issue in issues {
                    members(issue, name)?;
                }
            }
            _ => {}
        }
    }
    Ok(())
}

/// The accepted event and its time.
fn event(raw: &[u8], now: i128) -> Result<Event> {
    shape(raw, "event")?;
    let mut event = serde_json::from_slice::<Event>(raw).unwrap_or_default();
    let given = |time: Option<i128>| {
        rules::Event {
            message: &event.message,
            service: &event.service.service,
            version: &event.service.version,
            function: &event.context.location.function,
            file: &event.context.location.file,
            line: event.context.location.line,
            user: &event.context.user,
        }
        .validate(now, time)
    };
    let mut time = given(None)?;
    if !event.time.is_empty() {
        let parsed = moment::parse(&event.time)
            .filter(|n| moment::is_strict(&event.time) && moment::in_years(*n))
            .ok_or_else(|| {
                wrong("Invalid event timestamp or time outside the local ingestion window.")
            })?;
        time = given(Some(parsed))?;
    }
    event.time = moment::sortable(time);
    Ok(event)
}

/// Events of one function whose messages begin with the same three words are
/// one group.
fn grouping(event: &Event) -> Result<String> {
    static WORD: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"\p{L}+").expect("fixed"));
    let words: Vec<&str> = WORD
        .find_iter(&event.message)
        .map(|word| word.as_str())
        .take(3)
        .collect();
    let key = go_json(&json!([event.context.location.function, words]))?;
    Ok(URL_SAFE_NO_PAD.encode(&Sha256::digest(key.as_bytes())[..16]))
}

/// JSON as Go's encoding/json writes it, because a hash covers its bytes.
fn go_json(value: &Value) -> Result<String> {
    Ok(serde_json::to_string(value)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029"))
}

fn is_group(id: &str) -> bool {
    id.len() == 22
        && id
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
}

fn scalar(text: &str, most: usize) -> bool {
    text.len() <= most && !text.chars().any(char::is_control)
}

/// Whether Go's url.Parse finds a host and no user in an HTTP or HTTPS URL.
fn is_web(url: &str) -> bool {
    let Some((scheme, rest)) = url.split_once("://") else {
        return false;
    };
    let host = rest.split(['/', '?', '#']).next().unwrap_or("");
    let port = host.rsplit_once(':').map_or("", |(_, port)| port);
    (scheme.eq_ignore_ascii_case("http") || scheme.eq_ignore_ascii_case("https"))
        && !host.is_empty()
        && !host.contains(['@', ' ', '%', '<', '>', '"', '\\', '^', '`', '{', '|', '}'])
        && (port.ends_with(']') || port.bytes().all(|b| b.is_ascii_digit()))
}

fn updated(raw: &[u8], id: &str) -> Result<Group> {
    shape(raw, "group")?;
    let mut group = serde_json::from_slice::<Group>(raw)
        .map_err(|_| wrong("Group name must match the selected resource."))?;
    let status =
        rules::Resolution::update(PROJECT.get(), id, &group.name, &group.id, &group.status)?;
    for issue in &group.issues {
        if !scalar(&issue.url, 512) || !is_web(&issue.url) {
            return Err(wrong(
                "Use an HTTP or HTTPS tracking issue URL without credentials.",
            ));
        }
    }
    group.id = id.into();
    group.status = status.as_str().into();
    Ok(group)
}

#[derive(Serialize, Deserialize, PartialEq, Clone)]
struct Query {
    kind: String,
    service: String,
    version: String,
    order: String,
    period: String,
    groups: Vec<String>,
    size: usize,
}

#[derive(Serialize, Deserialize)]
struct Cursor {
    query: Query,
    revision: i64,
    offset: usize,
    end: String,
}

fn period(name: &str) -> Option<i128> {
    Some(match name {
        "PERIOD_1_HOUR" => DAY / 24,
        "PERIOD_6_HOURS" => DAY / 4,
        "PERIOD_1_DAY" => DAY,
        "PERIOD_1_WEEK" => 7 * DAY,
        "PERIOD_30_DAYS" => 30 * DAY,
        _ => return None,
    })
}

fn size(text: &str) -> Result<usize> {
    match text.parse::<i64>() {
        Ok(0) => Ok(20),
        Ok(n @ 1..=100) => Ok(n as usize),
        _ => Err(wrong("Use pageSize from zero through 100.")),
    }
}

fn observed(kind: &str, values: &Values) -> Result<(Query, String)> {
    let mut query = Query {
        kind: kind.into(),
        service: first(values, "serviceFilter.service").into(),
        version: first(values, "serviceFilter.version").into(),
        order: first(values, "order").into(),
        period: first(values, "timeRange.period").into(),
        groups: values.get("groupId").cloned().unwrap_or_default(),
        size: 20,
    };
    if !scalar(&query.service, 128) || !scalar(&query.version, 128) {
        return Err(wrong("Invalid service filter."));
    }
    if matches!(query.period.as_str(), "" | "PERIOD_UNSPECIFIED") {
        query.period = "PERIOD_1_DAY".into();
    }
    period(&query.period).ok_or_else(|| wrong("Unknown time range."))?;
    if query.groups.len() > 16 || kind == "events" && query.groups.len() != 1 {
        return Err(wrong("Events require exactly one groupId."));
    }
    if !query.groups.iter().all(|id| is_group(id)) {
        return Err(wrong("Invalid groupId."));
    }
    if !query.order.is_empty() && kind != "stats" {
        return Err(wrong("Order applies to group statistics."));
    }
    if matches!(query.order.as_str(), "" | "GROUP_ORDER_UNSPECIFIED") {
        query.order = "COUNT_DESC".into();
    }
    if !matches!(
        query.order.as_str(),
        "COUNT_DESC" | "LAST_SEEN_DESC" | "CREATED_DESC" | "AFFECTED_USERS_DESC"
    ) {
        return Err(wrong("Unknown statistics order."));
    }
    if values.contains_key("pageSize") {
        query.size = size(first(values, "pageSize"))?;
    }
    Ok((query, first(values, "pageToken").into()))
}

fn log_name() -> String {
    format!("projects/{PROJECT}/logs/clouderrorreporting.googleapis.com%2Freported_errors")
}

fn logged(raw: &[u8]) -> Result<(Query, String)> {
    #[derive(Deserialize, Default)]
    #[serde(default)]
    struct Read {
        #[serde(rename = "resourceNames")]
        names: Vec<Option<String>>,
        filter: String,
        #[serde(rename = "orderBy")]
        order: String,
        #[serde(rename = "pageSize")]
        size: i64,
        #[serde(rename = "pageToken")]
        token: String,
    }
    shape(raw, "logs")?;
    let input: Read =
        serde_json::from_slice(raw).map_err(|_| wrong("Malformed log list request."))?;
    if input.names != [Some(format!("projects/{PROJECT}"))] {
        return Err(forbidden());
    }
    let wanted = format!("\"{}\"", log_name());
    if !input
        .filter
        .split_once('=')
        .is_some_and(|(field, value)| field.trim() == "logName" && value.trim() == wanted)
    {
        return Err(unserved(
            "Select the reported_errors source log using an exact logName filter.",
        ));
    }
    let order = match input.order.as_str() {
        "" | "timestamp asc" => "timestamp asc",
        "timestamp desc" => "timestamp desc",
        _ => return Err(unserved("Only timestamp log ordering is supported.")),
    };
    let query = Query {
        kind: "logs".into(),
        service: String::new(),
        version: String::new(),
        order: order.into(),
        period: String::new(),
        groups: Vec::new(),
        size: size(&input.size.to_string())?,
    };
    Ok((query, input.token))
}

fn cursor(query: Query, token: &str, revision: i64, now: i128, key: &[u8]) -> Result<Cursor> {
    if token.is_empty() {
        return Ok(Cursor {
            query,
            revision,
            offset: 0,
            end: moment::sortable(now),
        });
    }
    if token.len() > 4096 || !is_sealed(token) {
        return Err(wrong("Invalid page token."));
    }
    let found = unseal(key, token)
        .and_then(|raw| serde_json::from_slice::<Cursor>(&raw).ok())
        .filter(|c| c.revision == revision && (1..=MAX_LOGS).contains(&c.offset))
        .ok_or_else(|| wrong("Expired or mismatched page token."))?;
    if found.query != query {
        return Err(wrong("The page token belongs to another query."));
    }
    Ok(found)
}

fn bump(tx: &Transaction<'_>) -> Result<()> {
    one(tx.execute(
        "UPDATE gcp_error_projects SET revision=revision+1 WHERE project=?",
        [PROJECT.get()],
    )?)
}

fn prune(tx: &Transaction<'_>, now: i128) -> Result<()> {
    let cut = moment::sortable(now - 30 * DAY);
    let expired: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_error_source_logs WHERE project=? AND stamp<?)",
        [PROJECT.get(), &cut],
        |r| r.get(0),
    )?;
    if !expired {
        return Ok(());
    }
    tx.execute(
        "DELETE FROM gcp_error_occurrences WHERE project=?1 AND log_id IN
         (SELECT insert_id FROM gcp_error_source_logs WHERE project=?1 AND stamp<?2)",
        [PROJECT.get(), &cut],
    )?;
    tx.execute(
        "DELETE FROM gcp_error_source_logs WHERE project=? AND stamp<?",
        [PROJECT.get(), &cut],
    )?;
    bump(tx)
}

fn resolution(status: &str) -> rules::Resolution {
    match status {
        "ACKNOWLEDGED" => rules::Resolution::Acknowledged,
        "RESOLVED" => rules::Resolution::Resolved,
        "MUTED" => rules::Resolution::Muted,
        _ => rules::Resolution::Open,
    }
}

fn group(tx: &Transaction<'_>, id: &str) -> Result<Group> {
    let (status, tracking): (String, String) = tx
        .query_row(
            "SELECT status,tracking FROM gcp_error_groups WHERE project=? AND id=?",
            [PROJECT.get(), id],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?
        .ok_or_else(|| missing("The requested error group does not exist."))?;
    Ok(Group {
        name: format!("projects/{PROJECT}/groups/{id}"),
        id: id.into(),
        status,
        issues: serde_json::from_str(&tracking)?,
    })
}

fn report(tx: &Transaction<'_>, host: &dyn Host, event: Event, now: i128) -> Result<()> {
    let id = grouping(&event)?;
    let (logs, groups): (i64, i64) = tx.query_row(
        "SELECT (SELECT COUNT(*) FROM gcp_error_source_logs WHERE project=?1),
         (SELECT COUNT(*) FROM gcp_error_groups WHERE project=?1)",
        [PROJECT.get()],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    let status: Option<String> = tx
        .query_row(
            "SELECT status FROM gcp_error_groups WHERE project=? AND id=?",
            [PROJECT.get(), &id],
            |r| r.get(0),
        )
        .optional()?;
    let decision = rules::report(
        logs as usize,
        groups as usize,
        status.as_deref().map(resolution),
    )?;
    tx.execute(
        "INSERT INTO gcp_error_groups(project,id,status,tracking) VALUES(?,?,?,'[]')
         ON CONFLICT(project,id) DO UPDATE SET status=excluded.status",
        [PROJECT.get(), &id, decision.resolution.as_str()],
    )?;
    let insert = tenka_sim_core::id::random_text(host)?;
    let mut payload = serde_json::to_value(&event)?;
    payload["@type"] =
        "type.googleapis.com/google.devtools.clouderrorreporting.v1beta1.ReportedErrorEvent".into();
    let entry = json!({
        "logName": log_name(), "insertId": insert, "timestamp": event.time,
        "receiveTimestamp": moment::sortable(now), "severity": "ERROR",
        "resource": {"type": "global", "labels": {"project_id": PROJECT}},
        "jsonPayload": payload,
    });
    one(tx.execute(
        "INSERT INTO gcp_error_source_logs(project,insert_id,stamp,document) VALUES(?,?,?,?)",
        [PROJECT.get(), &insert, &event.time, &entry.to_string()],
    )?)?;
    if decision.link_occurrence {
        one(tx.execute(
            "INSERT INTO gcp_error_occurrences(project,log_id,group_id) VALUES(?,?,?)",
            [PROJECT.get(), &insert, &id],
        )?)?;
    }
    bump(tx)
}

/// Keeps every source log and group. Only a resolved group opens again.
fn clear(tx: &Transaction<'_>) -> Result<()> {
    tx.execute(
        "DELETE FROM gcp_error_occurrences WHERE project=?",
        [PROJECT.get()],
    )?;
    tx.execute(
        "UPDATE gcp_error_groups SET status='OPEN' WHERE project=? AND status='RESOLVED'",
        [PROJECT.get()],
    )?;
    bump(tx)
}

fn update(tx: &Transaction<'_>, given: &Group) -> Result<Group> {
    group(tx, &given.id)?;
    one(tx.execute(
        "UPDATE gcp_error_groups SET status=?,tracking=? WHERE project=? AND id=?",
        [
            &given.status,
            &serde_json::to_string(&given.issues)?,
            PROJECT.get(),
            &given.id,
        ],
    )?)?;
    bump(tx)?;
    group(tx, &given.id)
}

#[derive(Default)]
struct Aggregate {
    id: String,
    first: String,
    last: String,
    count: usize,
    users: BTreeSet<String>,
    services: BTreeSet<ServiceContext>,
    sample: Event,
}

fn observations(tx: &Transaction<'_>, query: &Query, begin: &str, end: &str) -> Result<Vec<Value>> {
    #[derive(Deserialize)]
    struct Log {
        #[serde(rename = "jsonPayload")]
        payload: Event,
    }
    let mut statement = tx.prepare(
        "SELECT o.group_id,l.document FROM gcp_error_occurrences o JOIN gcp_error_source_logs l
         ON l.project=o.project AND l.insert_id=o.log_id WHERE o.project=? ORDER BY l.stamp DESC,l.insert_id DESC",
    )?;
    let rows = statement
        .query_map([PROJECT.get()], |r| {
            Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut events = Vec::new();
    let mut groups = BTreeMap::<String, Aggregate>::new();
    for (id, document) in rows {
        if !query.groups.is_empty() && !query.groups.contains(&id) {
            continue;
        }
        let event = serde_json::from_str::<Log>(&document)?.payload;
        if !query.service.is_empty() && event.service.service != query.service
            || !query.version.is_empty() && event.service.version != query.version
            || event.time.as_str() > end
        {
            continue;
        }
        let in_time = event.time.as_str() >= begin;
        if query.kind == "events" {
            if in_time {
                events.push(serde_json::to_value(&event)?);
            }
            continue;
        }
        let found = groups.entry(id.clone()).or_default();
        found.id = id;
        found.first.clone_from(&event.time);
        if !in_time {
            continue;
        }
        found.count += 1;
        found.services.insert(event.service.clone());
        if !event.context.user.is_empty() {
            found.users.insert(event.context.user.clone());
        }
        if found.count == 1 {
            found.last.clone_from(&event.time);
            found.sample = event;
        }
    }
    if query.kind == "events" {
        return Ok(events);
    }
    let mut found: Vec<Aggregate> = groups.into_values().filter(|g| g.count > 0).collect();
    // The groups are in the order of their IDs, which the sort keeps for equals.
    match query.order.as_str() {
        "COUNT_DESC" => found.sort_by_key(|g| std::cmp::Reverse(g.count)),
        "LAST_SEEN_DESC" => found.sort_by(|a, b| b.last.cmp(&a.last)),
        "CREATED_DESC" => found.sort_by(|a, b| b.first.cmp(&a.first)),
        _ => found.sort_by_key(|g| std::cmp::Reverse(g.users.len())),
    }
    found
        .into_iter()
        .map(|g| {
            Ok(json!({
                "group": group(tx, &g.id)?, "count": g.count.to_string(),
                "affectedUsersCount": g.users.len().to_string(), "firstSeenTime": g.first,
                "lastSeenTime": g.last, "representative": g.sample,
                "affectedServices": g.services, "numAffectedServices": g.services.len(),
            }))
        })
        .collect()
}

fn list(
    tx: &Transaction<'_>,
    (query, token): (Query, String),
    now: i128,
    key: &[u8],
) -> Result<Value> {
    let revision: i64 = tx.query_row(
        "SELECT revision FROM gcp_error_projects WHERE project=?",
        [PROJECT.get()],
        |r| r.get(0),
    )?;
    let mut cursor = cursor(query, &token, revision, now, key)?;
    let query = &cursor.query;
    let mut reply = json!({});
    let (member, items) = if query.kind == "logs" {
        let way = if query.order == "timestamp desc" {
            "DESC"
        } else {
            "ASC"
        };
        let documents = tx
            .prepare(&format!(
                "SELECT document FROM gcp_error_source_logs WHERE project=? ORDER BY stamp {way},insert_id {way}"
            ))?
            .query_map([PROJECT.get()], |r| r.get::<_, String>(0))?
            .collect::<rusqlite::Result<Vec<_>>>()?;
        let items = documents
            .iter()
            .map(|d| serde_json::from_str(d))
            .collect::<serde_json::Result<Vec<Value>>>()?;
        ("entries", items)
    } else {
        let end = moment::parse(&cursor.end).ok_or("a page token without a time")?;
        let begin = moment::sortable(end - period(&query.period).unwrap_or(DAY));
        let items = observations(tx, query, &begin, &cursor.end)?;
        reply["timeRangeBegin"] = begin.into();
        if query.kind == "stats" {
            ("errorGroupStats", items)
        } else {
            ("errorEvents", items)
        }
    };
    let count = items.len();
    let start = cursor.offset.min(count);
    let stop = (start + query.size).min(count);
    reply[member] = items[start..stop].into();
    if stop < count {
        cursor.offset = stop;
        reply["nextPageToken"] = seal(key, &serde_json::to_vec(&cursor)?).into();
    }
    Ok(reply)
}

fn route(request: &Request<Vec<u8>>) -> Result<(&'static str, &str)> {
    let path = request.uri().path();
    let method = request.method();
    if path == LOGS_PATH && method == Method::POST {
        return Ok(("logs", ""));
    }
    let parts: Vec<&str> = path[1..].split('/').collect();
    let (project, rest) = match parts.as_slice() {
        [
            "clouderrorreporting",
            "v1beta1",
            "projects",
            project,
            rest @ ..,
        ] if !rest.is_empty() => (*project, rest),
        _ => {
            return Err(unserved(
                "Use the supported project-global Error Reporting v1beta1 routes.",
            ));
        }
    };
    if project != PROJECT {
        return Err(forbidden());
    }
    Ok(match (method.as_str(), rest) {
        (_, ["groups", id]) if !is_group(id) => {
            return Err(wrong("Invalid group identifier."));
        }
        ("GET", ["groups", id]) => ("get", id),
        ("PUT", ["groups", id]) => ("update", id),
        ("POST", ["events:report"]) => ("report", ""),
        ("GET", ["events"]) => ("events", ""),
        ("GET", ["groupStats"]) => ("stats", ""),
        ("DELETE", ["events"]) => ("clear", ""),
        _ => {
            return Err(unserved(
                "This Error Reporting method or location is outside the local project-global subset.",
            ));
        }
    })
}

fn options(raw: &str, kind: &str) -> Result<Values> {
    let values = parameters(raw).ok_or_else(|| wrong("Malformed query parameters."))?;
    for (name, items) in &values {
        if items.len() != 1 && !(name == "groupId" && kind == "stats") {
            return Err(wrong("Repeated query parameter."));
        }
        match name.as_str() {
            "alt" if items[0] != "json" => return Err(wrong("Only JSON is supported.")),
            "prettyPrint" if !matches!(items[0].as_str(), "true" | "false") => {
                return Err(wrong("Invalid prettyPrint."));
            }
            "alt" | "prettyPrint" => {}
            "pageSize"
            | "pageToken"
            | "groupId"
            | "timeRange.period"
            | "serviceFilter.service"
            | "serviceFilter.version"
            | "order" => {
                if !matches!(kind, "events" | "stats") {
                    return Err(wrong("List parameter on another operation."));
                }
            }
            _ => return Err(unserved("Unsupported Error Reporting query option.")),
        }
    }
    Ok(values)
}

fn answer(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Result<Value> {
    if subject != OWNER {
        return Err(forbidden());
    }
    let (kind, id) = route(request)?;
    let values = options(request.uri().query().unwrap_or(""), kind)?;
    let body = request.body();
    if body.len() > MAX_WIRE {
        return Err(wrong("Request is too large or cannot be read."));
    }
    if matches!(kind, "report" | "update" | "logs") {
        if !crate::rest::is_json(request.headers()) {
            return Err(wrong("Use application/json for the request body."));
        }
    } else if !blank(body) {
        return Err(wrong("This method requires an empty request body."));
    }
    let now = host.unix_nanos();
    let tx = db.transaction()?;
    prune(&tx, now)?;
    let reply = match kind {
        "report" => {
            report(&tx, host, event(body, now)?, now)?;
            empty()
        }
        "clear" => {
            clear(&tx)?;
            empty()
        }
        "get" => serde_json::to_value(group(&tx, id)?)?,
        "update" => serde_json::to_value(update(&tx, &updated(body, id)?)?)?,
        "logs" => list(&tx, logged(body)?, now, run_key(host)?)?,
        _ => list(&tx, observed(kind, &values)?, now, run_key(host)?)?,
    };
    tx.commit()?;
    Ok(reply)
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    plain(
        answer(db, host, subject, request),
        "The local Error Reporting operation could not be committed.",
    )
}
