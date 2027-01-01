//! The native Cloud Trace v1 API of the local project. Spans are kept as
//! separate observations, also when an ID is repeated.
use crate::front::{
    Fault, Result, Values, blank, empty, exhausted, fault, first, is_sealed, missing, parameters,
    plain, run_key, seal, unseal, unserved, wrong,
};
use crate::{OWNER, PROJECT};
use crate::{message::Members, moment};
use http::{Method, Request, Response};
use rusqlite::{Connection, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json, value::RawValue};
use std::collections::BTreeMap;
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::trace as rules;
use tenka_sim_wire::local::valid_unicode_escapes;

const MAX_BODY: usize = 256 << 10;
const MAX_PROJECT_SPANS: i64 = 1024;
const MAX_TRACE_SPANS: i64 = 128;
const RETENTION_SECONDS: i64 = 30 * 24 * 3600;

pub fn owns(path: &str) -> bool {
    path == "/cloudtrace" || path.starts_with("/cloudtrace/")
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "console": true, "project": PROJECT,
        "endpoint": "/_simulator/providers/gcp/cloudtrace/v1",
        "methods": ["patchTraces", "get", "list"],
        "views": ["MINIMAL", "ROOTSPAN", "COMPLETE"],
        "reference": "/_simulator/docs/gcp-trace.html",
    })))
}

#[derive(Deserialize, Serialize, Clone, Default)]
struct Span {
    #[serde(rename = "spanId", default)]
    id: String,
    #[serde(
        rename = "parentSpanId",
        default,
        skip_serializing_if = "String::is_empty"
    )]
    parent: String,
    #[serde(default)]
    name: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    kind: String,
    #[serde(rename = "startTime", default)]
    start: String,
    #[serde(rename = "endTime", default)]
    end: String,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    labels: BTreeMap<String, String>,
}

#[derive(Deserialize, Serialize)]
struct Trace {
    #[serde(rename = "projectId", default)]
    project: String,
    #[serde(rename = "traceId", default)]
    id: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    spans: Vec<Span>,
}

#[derive(Deserialize)]
struct Batch {
    #[serde(default)]
    traces: Vec<Trace>,
}

/// One request has one meaning: every member is known, given once, not null.
/// nested is set for a list in a list, which the typed reader would take as a
/// trace or a span.
fn known(raw: &RawValue, parent: &str, depth: usize, nested: &mut bool) -> bool {
    let text = raw.get();
    if depth > 7 || text == "null" {
        return false;
    }
    if text.starts_with('{') {
        let Ok(Members(pairs)) = serde_json::from_str(text) else {
            return false;
        };
        let names: &[&str] = match parent {
            "batch" => &["traces"],
            "traces" => &["projectId", "traceId", "spans"],
            "spans" => &[
                "spanId",
                "parentSpanId",
                "name",
                "kind",
                "startTime",
                "endTime",
                "labels",
            ],
            _ => &[],
        };
        let mut seen = std::collections::BTreeSet::new();
        return pairs.iter().all(|(key, item)| {
            (parent == "labels" || names.contains(&key.as_str()))
                && seen.insert(key)
                && known(item, key, depth + 1, nested)
        });
    }
    if text.starts_with('[') {
        let items: Vec<&RawValue> = serde_json::from_str(text).unwrap_or_default();
        return matches!(parent, "traces" | "spans")
            && items.iter().all(|item| {
                *nested |= item.get().starts_with('[');
                known(item, parent, depth + 1, nested)
            });
    }
    true
}

fn time(text: &str) -> rules::Timestamp {
    if !moment::is_strict(text) {
        return rules::Timestamp::InvalidFormat;
    }
    match moment::parse(text) {
        Some(nanos) if moment::in_years(nanos) => rules::Timestamp::UnixNanos(nanos),
        _ => rules::Timestamp::InvalidCalendar,
    }
}

fn nanos(text: &str) -> Result<i128> {
    match time(text) {
        rules::Timestamp::UnixNanos(nanos) => Ok(nanos),
        rules::Timestamp::InvalidFormat => Err(wrong(
            "An RFC 3339 timestamp with at most nanosecond precision is required.",
        )),
        rules::Timestamp::InvalidCalendar => Err(wrong("An RFC 3339 timestamp is required.")),
    }
}

fn decode(raw: &[u8], now: i128) -> Result<Vec<Trace>> {
    if std::str::from_utf8(raw).is_err() || !valid_unicode_escapes(raw) {
        return Err(wrong("Invalid UTF-8 or request too large."));
    }
    let mut nested = false;
    let mut members = serde_json::Deserializer::from_slice(raw).into_iter::<&RawValue>();
    if !matches!(members.next(), Some(Ok(root)) if known(root, "batch", 0, &mut nested)) {
        return Err(wrong("Invalid trace JSON members."));
    }
    if members.next().is_some() {
        return Err(wrong("Trailing trace JSON."));
    }
    let mut traces = serde_json::from_slice::<Batch>(raw)
        .ok()
        .filter(|_| !nested)
        .ok_or_else(|| wrong("Supply a nonempty array of traces within the local request limit."))?
        .traces;
    let pairs: Vec<Vec<Vec<(&str, &str)>>> = traces
        .iter()
        .map(|t| {
            t.spans
                .iter()
                .map(|s| {
                    s.labels
                        .iter()
                        .map(|(k, v)| (k.as_str(), v.as_str()))
                        .collect()
                })
                .collect()
        })
        .collect();
    let spans: Vec<Vec<rules::Span<'_>>> = traces
        .iter()
        .zip(&pairs)
        .map(|(t, labels)| {
            t.spans
                .iter()
                .zip(labels)
                .map(|(s, labels)| rules::Span {
                    id: &s.id,
                    parent: &s.parent,
                    name: &s.name,
                    kind: &s.kind,
                    labels,
                    start: time(&s.start),
                    end: time(&s.end),
                })
                .collect()
        })
        .collect();
    let given: Vec<rules::Trace<'_>> = traces
        .iter()
        .zip(&spans)
        .map(|(t, spans)| rules::Trace {
            project: &t.project,
            id: &t.id,
            spans,
        })
        .collect();
    rules::validate_batch(PROJECT.get(), &given, now).map_err(wrong)?;
    for span in traces.iter_mut().flat_map(|t| &mut t.spans) {
        span.start = moment::sortable(nanos(&span.start)?);
        span.end = moment::sortable(nanos(&span.end)?);
    }
    Ok(traces)
}

fn record(tx: &Transaction<'_>, traces: &[Trace], now: i64) -> Result<()> {
    tx.execute(
        "DELETE FROM gcp_trace_spans WHERE project=? AND observed<=?",
        params![PROJECT, now - RETENTION_SECONDS],
    )?;
    let mut total: i64 = tx.query_row(
        "SELECT COUNT(*) FROM gcp_trace_spans WHERE project=?",
        [PROJECT.get()],
        |r| r.get(0),
    )?;
    let full = || exhausted("Local span storage is full.");
    let mut additions = BTreeMap::<&str, i64>::new();
    for trace in traces {
        *additions.entry(&trace.id).or_default() += trace.spans.len() as i64;
        total += trace.spans.len() as i64;
    }
    if total > MAX_PROJECT_SPANS {
        return Err(full());
    }
    for (id, more) in additions {
        let stored: i64 = tx.query_row(
            "SELECT COUNT(*) FROM gcp_trace_spans WHERE project=? AND trace_id=?",
            [PROJECT.get(), id],
            |r| r.get(0),
        )?;
        if stored + more > MAX_TRACE_SPANS {
            return Err(full());
        }
    }
    for trace in traces {
        for span in &trace.spans {
            crate::front::one(tx.execute(
                "INSERT INTO gcp_trace_spans(project,trace_id,observed,start_time,end_time,document) VALUES(?,?,?,?,?,?)",
                params![PROJECT, trace.id, now, span.start, span.end, serde_json::to_string(span)?],
            )?)?;
        }
    }
    Ok(())
}

fn read(tx: &Transaction<'_>, id: &str, high: i64, cutoff: i64, roots: bool) -> Result<Trace> {
    let mut statement = tx.prepare(
        "SELECT document FROM gcp_trace_spans WHERE project=? AND trace_id=? AND sequence<=? AND observed>? ORDER BY sequence",
    )?;
    let documents = statement
        .query_map(params![PROJECT, id, high, cutoff], |r| {
            r.get::<_, String>(0)
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    if documents.is_empty() {
        return Err(missing("Trace not found."));
    }
    let mut spans = Vec::new();
    for document in documents {
        let span: Span = serde_json::from_str(&document)?;
        if !roots || matches!(span.parent.as_str(), "" | "0") {
            spans.push(span);
        }
    }
    Ok(Trace {
        project: PROJECT.to_string(),
        id: id.into(),
        spans,
    })
}

#[derive(Serialize, Deserialize, PartialEq)]
struct Query {
    start: String,
    end: String,
    view: String,
    size: usize,
}

#[derive(Serialize, Deserialize)]
struct Page {
    query: Query,
    after: String,
    high: i64,
}

fn query(values: &Values) -> Result<Query> {
    let start = nanos(first(values, "startTime"))?;
    let end = nanos(first(values, "endTime"))?;
    if end < start {
        return Err(wrong("endTime precedes startTime."));
    }
    let view = match first(values, "view") {
        "" | "VIEW_TYPE_UNSPECIFIED" => "MINIMAL",
        view @ ("MINIMAL" | "ROOTSPAN" | "COMPLETE") => view,
        _ => return Err(wrong("Unknown trace view.")),
    };
    if values.contains_key("filter")
        || values.contains_key("orderBy") && first(values, "orderBy") != "trace_id"
    {
        return Err(unserved(
            "The local list supports the trace_id order and no filters.",
        ));
    }
    let mut size = 25;
    if values.contains_key("pageSize") {
        let given: i32 = first(values, "pageSize")
            .parse()
            .map_err(|_| wrong("Invalid pageSize."))?;
        if given > 0 {
            size = usize::try_from(given).unwrap_or(50).min(50);
        }
    }
    Ok(Query {
        start: moment::sortable(start),
        end: moment::sortable(end),
        view: view.into(),
        size,
    })
}

fn position(query: Query, token: &str, key: &[u8]) -> Result<Page> {
    if token.is_empty() {
        return Ok(Page {
            query,
            after: String::new(),
            high: 0,
        });
    }
    let bad = || wrong("Invalid page token.");
    if token.len() > 2048 || !is_sealed(token) {
        return Err(bad());
    }
    unseal(key, token)
        .and_then(|raw| serde_json::from_slice::<Page>(&raw).ok())
        .filter(|p| p.query == query && rules::valid_trace_id(&p.after) && p.high > 0)
        .ok_or_else(|| wrong("Invalid page token for this trace query."))
}

fn list(tx: &Transaction<'_>, mut page: Page, cutoff: i64, key: &[u8]) -> Result<Value> {
    if page.after.is_empty() {
        page.high = tx.query_row(
            "SELECT coalesce(max(sequence),0) FROM gcp_trace_spans WHERE project=?",
            [PROJECT.get()],
            |r| r.get(0),
        )?;
    }
    // The interval matches any stored span. The other reads use the same high
    // mark, so that a page does not change while spans arrive.
    let mut ids = tx
        .prepare(
            "SELECT DISTINCT trace_id FROM gcp_trace_spans
             WHERE project=? AND sequence<=? AND observed>? AND trace_id>? AND start_time<=? AND end_time>=?
             ORDER BY trace_id LIMIT ?",
        )?
        .query_map(
            params![PROJECT, page.high, cutoff, page.after, page.query.end, page.query.start, page.query.size as i64 + 1],
            |r| r.get::<_, String>(0),
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut next = None;
    if ids.len() > page.query.size {
        ids.truncate(page.query.size);
        page.after = ids.last().cloned().unwrap_or_default();
        next = Some(seal(key, &serde_json::to_vec(&page)?));
    }
    let mut traces = Vec::new();
    for id in ids {
        traces.push(if page.query.view == "MINIMAL" {
            Trace {
                project: PROJECT.to_string(),
                id,
                spans: Vec::new(),
            }
        } else {
            read(tx, &id, page.high, cutoff, page.query.view == "ROOTSPAN")?
        });
    }
    let mut reply = json!({ "traces": traces });
    if let Some(next) = next {
        reply["nextPageToken"] = next.into();
    }
    Ok(reply)
}

fn options(raw: &str, is_list: bool) -> Result<Values> {
    let values = parameters(raw).ok_or_else(|| wrong("Malformed query parameters."))?;
    for (name, items) in &values {
        let [value] = items.as_slice() else {
            return Err(wrong("Repeated query parameter."));
        };
        match name.as_str() {
            "alt" if value != "json" => {
                return Err(wrong("Only the JSON representation is supported."));
            }
            "prettyPrint" if !matches!(value.as_str(), "true" | "false") => {
                return Err(wrong("Invalid prettyPrint value."));
            }
            "alt" | "prettyPrint" => {}
            "startTime" | "endTime" | "view" | "pageSize" | "pageToken" | "filter" | "orderBy" => {
                if !is_list {
                    return Err(wrong("This query parameter applies only to ListTraces."));
                }
            }
            _ => return Err(wrong("Unsupported query parameter.")),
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
    let denied = |message: &str| fault(403, "PERMISSION_DENIED", message);
    if subject != OWNER {
        return Err(denied("The local project owner is required."));
    }
    let unknown = || unserved("Unsupported local Cloud Trace method or path.");
    let parts: Vec<&str> = request.uri().path()[1..].split('/').collect();
    let (project, id) = match parts[..] {
        ["cloudtrace", "v1", "projects", project, "traces"] => (project, None),
        ["cloudtrace", "v1", "projects", project, "traces", id] => (project, Some(id)),
        _ => return Err(unknown()),
    };
    if project != PROJECT {
        return Err(denied("Project is outside the local scope."));
    }
    let get = request.method() == Method::GET;
    let patch = request.method() == Method::PATCH && id.is_none();
    if !get && !patch {
        return Err(unknown());
    }
    let values = options(request.uri().query().unwrap_or(""), get && id.is_none())?;
    let body = request.body();
    if body.len() > MAX_BODY {
        return Err(wrong(
            "The trace request exceeds the local limit or could not be read.",
        ));
    }
    let now = host.unix_nanos();
    let seconds = now.div_euclid(moment::SECOND) as i64;
    if patch {
        if !crate::rest::is_json(request.headers()) {
            return Err(wrong("PatchTraces requires application/json."));
        }
        let traces = decode(body, now)?;
        let tx = db.transaction()?;
        record(&tx, &traces, seconds)?;
        tx.commit()?;
        return Ok(empty());
    }
    if !blank(body) {
        return Err(wrong("A read requires an empty request body."));
    }
    let cutoff = seconds - RETENTION_SECONDS;
    let tx = db.transaction()?;
    if let Some(id) = id {
        if !rules::valid_trace_id(id) {
            return Err(wrong("Invalid trace ID."));
        }
        return Ok(serde_json::to_value(read(
            &tx,
            id,
            i64::MAX,
            cutoff,
            false,
        )?)?);
    }
    let key = run_key(host)?;
    let page = position(query(&values)?, first(&values, "pageToken"), key)?;
    list(&tx, page, cutoff, key)
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let answer: std::result::Result<Value, Fault> = answer(db, host, subject, request);
    plain(answer, "The local trace operation did not complete.")
}
