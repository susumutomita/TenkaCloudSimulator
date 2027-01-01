//! Read metadata from one project's dataset snapshot.
use super::{Collection, Error, Names, Record, Result, Syntax, Value, describe, list_page};
use crate::{
    front::{first, parameters},
    rest,
    text::{clip, quote},
};
use http::{Method, Request, Response};
use serde_json::json;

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
    let path = request
        .uri()
        .path()
        .strip_prefix("/bigquery/v2/projects/")?;
    let (requested, resource) = path.split_once('/')?;
    if requested != project {
        return None;
    }
    let id = match resource.split_once('/') {
        None if resource == "datasets" => None,
        Some(("datasets", raw)) if !raw.contains('/') => {
            let Some(decoded) =
                rest::decode(raw, false).filter(|name| name.len() <= 1024 && Names.table(name))
            else {
                return Some(refusal(Error::invalid("Invalid ID in the path.")));
            };
            Some(decoded)
        }
        _ => return None,
    };
    let query = request.uri().query().unwrap_or_default();
    Some(
        match read(project, records, id.as_deref(), query, request.body()) {
            Ok(value) => rest::reply(200, &value),
            Err(error) => refusal(error),
        },
    )
}

fn refusal(error: Error) -> Response<Vec<u8>> {
    let status = match error.status {
        400 => "INVALID_ARGUMENT",
        404 => "NOT_FOUND",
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
    read(project, records, id, raw_query, &[])
}

fn read(
    project: &str,
    records: &[Record],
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
    let datasets = Collection {
        project,
        dataset: None,
        records,
    };
    let mut reply = if let Some(id) = id {
        describe(&datasets, datasets.get(id)?, true)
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
        let size = page_size(first(&params, "maxResults"));
        list_page(&datasets, all, first(&params, "pageToken"), size)?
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
