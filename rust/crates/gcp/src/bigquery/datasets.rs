//! Read metadata from one project's dataset snapshot.
use super::{Collection, Error, Names, Record, Result, Syntax, Value, describe, list_page};
use crate::{
    front::{first, parameters},
    rest,
    text::{clip, quote},
};
use http::{Method, Request, Response};
use rusqlite::{Connection, params};
use serde_json::json;

pub(super) const PREFIX: &str = "/bigquery/v2/projects/";
fn route(path: &str) -> Option<(&str, Option<&str>)> {
    let (project, resource) = path.strip_prefix(PREFIX)?.split_once('/')?;
    match resource.split_once('/') {
        None if resource == "datasets" => Some((project, None)),
        Some(("datasets", raw)) if !raw.contains('/') => Some((project, Some(raw))),
        _ => None,
    }
}

pub(super) enum Selection<'a> {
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

pub(super) fn refusal(error: Error) -> Response<Vec<u8>> {
    let status = match error.status {
        400 => "INVALID_ARGUMENT",
        403 => "PERMISSION_DENIED",
        404 => "NOT_FOUND",
        409 => "ALREADY_EXISTS",
        412 => "FAILED_PRECONDITION",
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
    let allowed: &[&str] = if id.is_none() {
        &["all", "maxResults", "pageToken"]
    } else {
        &[]
    };
    let params = validate(raw_query, allowed, body, 0)?;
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
    project_fields(&mut reply, first(&params, "fields"));
    Ok(reply)
}

pub(super) fn validate(
    raw_query: &str,
    allowed: &[&str],
    body: &[u8],
    limit: usize,
) -> Result<crate::front::Values> {
    let params =
        parameters(raw_query).ok_or_else(|| Error::invalid("Malformed query parameters."))?;
    for (name, values) in &params {
        let supported = match name.as_str() {
            "prettyPrint" | "fields" => true,
            "alt" => first(&params, name) == "json",
            _ => allowed.contains(&name.as_str()),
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
    if body.len() > limit.max(1) {
        return Err(Error::invalid(
            "The request body is too large for this method of the simulator or could not be read.",
        ));
    }
    if limit == 0 && !matches!(body, [] | [b' ' | b'\t'..=b'\r']) {
        return Err(Error::invalid("The request body must be empty."));
    }
    Ok(params)
}

pub(super) fn project_fields(reply: &mut Value, fields: &str) {
    if !matches!(fields, "" | "*")
        && let Value::Object(object) = reply
    {
        object.retain(|key, _| fields.split(',').any(|field| field == key));
    }
}

pub(super) fn stored(
    db: &Connection,
    project: &str,
    id: Option<&str>,
    request: &Request<Vec<u8>>,
) -> Result<Value> {
    read(
        project,
        Source::Stored(db),
        id,
        request.uri().query().unwrap_or_default(),
        request.body(),
    )
}

pub(super) fn page_size(text: &str) -> Result<Option<usize>> {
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
pub(super) fn load(
    db: &Connection,
    project: &str,
    selection: &Selection<'_>,
) -> Result<Vec<Record>> {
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

pub(super) fn internal<T>(_: T) -> Error {
    Error::new(
        500,
        "internalError",
        "The local BigQuery operation did not complete.",
    )
}
