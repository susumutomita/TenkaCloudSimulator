//! Read metadata from one project's dataset snapshot.
use super::{Collection, Error, Names, Record, Result, Syntax, Value, describe, list_page};
use crate::{OWNER, PROJECT};
use crate::{
    front::{first, parameters},
    rest,
    text::{clip, quote},
};
use http::{Method, Request, Response};
use rusqlite::{Connection, params};
use serde_json::json;
use tenka_sim_rules::gcp::rest::{Method as Operation, Project};

const PREFIX: &str = "/bigquery/v2/projects/";
const GET: Operation<'static> = Operation {
    permission: "bigquery.datasets.get",
    query: &[],
    body_limit: 0,
};

fn route(path: &str) -> Option<(&str, Option<&str>)> {
    let (project, resource) = path.strip_prefix(PREFIX)?.split_once('/')?;
    match resource.split_once('/') {
        None if resource == "datasets" => Some((project, None)),
        Some(("datasets", raw)) if !raw.contains('/') => Some((project, Some(raw))),
        _ => None,
    }
}

pub fn owns(path: &str) -> bool {
    route(path).is_some()
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "console":false, "project":PROJECT, "endpoint":"/_simulator/providers/gcp/bigquery/v2",
        "methods":["datasets.get","datasets.list"]
    })))
}

pub fn handle(
    db: &Connection,
    _: &dyn tenka_sim_core::Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let unsupported = || {
        refusal(Error::new(
            501,
            "notImplemented",
            "The simulator does not serve this BigQuery method.",
        ))
    };
    let Some((requested, raw)) = route(request.uri().path()) else {
        return unsupported();
    };
    if request.method() != Method::GET || requested.is_empty() {
        return unsupported();
    }
    let context = Project {
        service: "BigQuery",
        project: PROJECT.get(),
        owner: OWNER.get(),
        locations: &[],
    };
    if let Err(denied) = context.authorize(Some(subject), requested, "", Some(&GET), None) {
        let name = clip(requested);
        let message = format!(
            "Access Denied: Project {name}: User does not have {} permission in project {name}.",
            GET.permission
        );
        let mut response = refusal(Error::new(denied.code, "accessDenied", message));
        response.headers_mut().insert(
            "x-simulator-gcp-permission",
            http::HeaderValue::from_static(GET.permission),
        );
        return response;
    }
    answer(context.project, Source::Stored(db), raw, request)
}

enum Selection<'a> {
    Get(&'a str),
    List {
        all: bool,
        after: String,
        size: usize,
    },
}

enum Source<'a> {
    Snapshot(&'a [Record]),
    Stored(&'a Connection),
}

/// Handle only the two dataset GET paths for an already admitted request.
/// The caller provides the project and matching snapshot. All other paths
/// and methods stay with the caller's normal fallback.
pub fn dataset_response(
    project: &str,
    records: &[Record],
    request: &Request<Vec<u8>>,
) -> Option<Response<Vec<u8>>> {
    if request.method() != Method::GET {
        return None;
    }
    let (requested, raw) = route(request.uri().path())?;
    if requested != project {
        return None;
    }
    Some(answer(project, Source::Snapshot(records), raw, request))
}

fn answer(
    project: &str,
    source: Source<'_>,
    raw: Option<&str>,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let id = match raw {
        None => None,
        Some(raw) => {
            let Some(decoded) =
                rest::decode(raw, false).filter(|name| name.len() <= 1024 && Names.table(name))
            else {
                return refusal(Error::invalid("Invalid ID in the path."));
            };
            Some(decoded)
        }
    };
    let query = request.uri().query().unwrap_or_default();
    match read(project, source, id.as_deref(), query, request.body()) {
        Ok(value) => rest::reply(200, &value),
        Err(error) => refusal(error),
    }
}

fn refusal(error: Error) -> Response<Vec<u8>> {
    let status = match error.status {
        400 => "INVALID_ARGUMENT",
        403 => "PERMISSION_DENIED",
        404 => "NOT_FOUND",
        501 => "UNIMPLEMENTED",
        _ => "INTERNAL",
    };
    rest::reply(
        error.status,
        &json!({"error": {
            "code": error.status, "status": status, "message": error.message,
            "errors": [{"domain": "global", "reason": error.reason, "message": error.message}]
        }}),
    )
}

/// The caller supplies the configured project and its datasets. A path ID
/// selects datasets.get, and the collection path selects datasets.list.
pub fn read_datasets(
    project: &str,
    records: &[Record],
    id: Option<&str>,
    raw_query: &str,
) -> Result<Value> {
    read(project, Source::Snapshot(records), id, raw_query, &[])
}

fn read(
    project: &str,
    source: Source<'_>,
    id: Option<&str>,
    raw_query: &str,
    body: &[u8],
) -> Result<Value> {
    let params =
        parameters(raw_query).ok_or_else(|| Error::invalid("Malformed query parameters."))?;
    for (name, values) in &params {
        let supported = match name.as_str() {
            "prettyPrint" | "fields" => true,
            "alt" => first(&params, name) == "json",
            "all" | "maxResults" | "pageToken" => id.is_none(),
            _ => false,
        };
        if !supported {
            return Err(Error::invalid(format!(
                "Query parameter {} is not supported by this method of the simulator.",
                quote(&clip(name))
            )));
        }
        if values.len() != 1 {
            return Err(Error::invalid(format!(
                "Query parameter {name} must appear once."
            )));
        }
    }
    let fields = first(&params, "fields");
    let select_fields = !matches!(fields, "" | "*");
    if select_fields
        && fields
            .split(',')
            .any(|key| key.is_empty() || !key.bytes().all(|c| c.is_ascii_alphabetic() || c == b'_'))
    {
        return Err(Error::invalid(
            "The simulator accepts only the names of top-level members in fields.",
        ));
    }
    if body.len() > 1 {
        return Err(Error::invalid(
            "The request body is too large for this method of the simulator or could not be read.",
        ));
    }
    if !matches!(body, [] | [b' ' | b'\t'..=b'\r']) {
        return Err(Error::invalid("The request body must be empty."));
    }
    let selection = if let Some(id) = id {
        Selection::Get(id)
    } else {
        let all = match first(&params, "all").to_ascii_lowercase().as_str() {
            "true" => true,
            "false" | "" => false,
            _ => {
                return Err(Error::invalid(
                    "Invalid value for all: it must be true or false.",
                ));
            }
        };
        let after = super::page_after(first(&params, "pageToken"), "datasets\n")?;
        let size = page_size(first(&params, "maxResults"))?
            .unwrap_or(50)
            .min(1000);
        Selection::List { all, after, size }
    };
    let stored;
    let records = match source {
        Source::Snapshot(records) => records,
        Source::Stored(db) => {
            stored = load(db, project, &selection)?;
            &stored
        }
    };
    let datasets = Collection {
        project,
        dataset: None,
        records,
    };
    let mut reply = match selection {
        Selection::List { all, after, size } => {
            list_page(&datasets, all, &after, Some(size), "datasets\n")
        }
        Selection::Get(id) => describe(&datasets, datasets.get(id)?, true),
    };
    if select_fields && let Value::Object(object) = &mut reply {
        object.retain(|key, _| fields.split(',').any(|field| field == key));
    }
    Ok(reply)
}

fn page_size(text: &str) -> Result<Option<usize>> {
    if text.is_empty() {
        return Ok(None);
    }
    let n = text
        .parse::<i64>()
        .ok()
        .filter(|n| *n >= 0)
        .ok_or_else(|| Error::invalid("Invalid value for maxResults."))?;
    Ok(Some(usize::try_from(n).unwrap_or(usize::MAX)))
}

// A single statement reads the requested dataset or one page plus the
// lookahead row used by the shared pagination code.
fn load(db: &Connection, project: &str, selection: &Selection<'_>) -> Result<Vec<Record>> {
    fn internal<T>(_: T) -> Error {
        Error::new(
            500,
            "internalError",
            "The local BigQuery operation did not complete.",
        )
    }
    let mut statement;
    let mut rows = match selection {
        Selection::List { all, after, size } => {
            let limit = i64::try_from(*size).map_err(internal)? + 1;
            statement = db.prepare(
                "SELECT seq,id,location,body,revision,created,modified FROM gcp_bigquery_datasets
                 WHERE project=? AND (? OR substr(id,1,1)<>'_') AND id>? ORDER BY id LIMIT ?"
            ).map_err(internal)?;
            statement.query(params![project, all, after, limit])
        }
        Selection::Get(id) => {
            statement = db.prepare(
                "SELECT seq,id,location,body,revision,created,modified FROM gcp_bigquery_datasets
                 WHERE project=? AND id=?"
            ).map_err(internal)?;
            statement.query(params![project, id])
        }
    }
    .map_err(internal)?;
    let mut records = Vec::new();
    while let Some(row) = rows.next().map_err(internal)? {
        let body: String = row.get(3).map_err(internal)?;
        records.push(Record {
            seq: row.get(0).map_err(internal)?,
            id: row.get(1).map_err(internal)?,
            location: row.get(2).map_err(internal)?,
            body: serde_json::from_str(&body).map_err(internal)?,
            revision: row.get(4).map_err(internal)?,
            created: row.get(5).map_err(internal)?,
            modified: row.get(6).map_err(internal)?,
            rows: 0,
            stored: 0,
            logical: 0,
        });
    }
    Ok(records)
}
