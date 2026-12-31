//! REST-JSON for local CodeCatalyst. The authenticated Actor comes from
//! ingress, not X-Simulator-Principal or any body field.
use super::{Actor, Error, Operation, Result, authorize, execute};
use http::{Request, Response};
use rusqlite::Connection;
use serde::Deserialize;
use serde_json::{Value, json};

#[derive(Default, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Fields {
    display_name: Option<String>,
    description: Option<String>,
    next_token: Option<String>,
    max_results: Option<usize>,
}
fn no_body(r: &Request<Vec<u8>>) -> Result<()> {
    if r.body().is_empty() {
        Ok(())
    } else {
        Err(Error::Validation("This operation takes no request body."))
    }
}
fn body(r: &Request<Vec<u8>>, allowed: &[&str]) -> Result<Fields> {
    if r.body().is_empty() {
        return Ok(Fields::default());
    }
    if r.body().len() > 16384 {
        return Err(Error::Validation("Request must fit in 16 KiB."));
    }
    let ct = r
        .headers()
        .get("content-type")
        .and_then(|v| v.to_str().ok())
        .ok_or(Error::Validation("Use one application/json object."))?;
    let (media, parameters) = ct.split_once(';').unwrap_or((ct, ""));
    if !media.trim().eq_ignore_ascii_case("application/json")
        || !tenka_sim_rules::logs::media_type(&format!("application/x-amz-json-1.1;{parameters}"))
    {
        return Err(Error::Validation("Use one application/json object."));
    }
    let values: serde_json::Map<String, Value> = serde_json::from_slice(r.body())
        .map_err(|_| Error::Validation("Use one application/json object."))?;
    if values.iter().any(|(k, _)| !allowed.contains(&k.as_str())) {
        return Err(Error::Validation("Unsupported request field."));
    }
    if values.values().any(Value::is_null) {
        return Err(Error::Validation("Use one application/json object."));
    }
    // Decode the original bytes again to detect duplicate struct members.
    serde_json::from_slice(r.body()).map_err(|error| {
        if error.to_string().starts_with("duplicate field") {
            Error::Validation("Use one application/json object.")
        } else {
            Error::Validation("Invalid field type.")
        }
    })
}
fn workflow_query(query: Option<&str>) -> Result<(Option<usize>, Option<String>)> {
    let Some(q) = query else {
        return Ok((None, None));
    };
    if q.len() > 1024
        || q.contains(';')
        || q.as_bytes().iter().enumerate().any(|(i, b)| {
            *b == b'%'
                && !q
                    .as_bytes()
                    .get(i + 1..i + 3)
                    .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit))
        })
    {
        return Err(Error::Validation("Unexpected query."));
    }
    let (mut limit, mut token) = (None, None);
    for (key, value) in form_urlencoded::parse(q.as_bytes()) {
        match key.as_ref() {
            "maxResults" if limit.is_none() => {
                let n = value
                    .parse::<usize>()
                    .map_err(|_| Error::Validation("Invalid maxResults."))?;
                if value != n.to_string() {
                    return Err(Error::Validation("Invalid maxResults."));
                }
                limit = Some(n);
            }
            "nextToken" if token.is_none() => token = Some(value.into_owned()),
            "maxResults" | "nextToken" => {
                return Err(Error::Validation("Duplicate workflow query parameter."));
            }
            _ => return Err(Error::Validation("Unsupported workflow query parameter.")),
        }
    }
    if limit.is_none() && token.is_none() {
        return Err(Error::Validation("Unexpected query."));
    }
    Ok((limit, token))
}

fn dispatch(
    db: &mut Connection,
    cancelled: impl FnOnce() -> bool,
    actor: &Actor<'_>,
    r: &Request<Vec<u8>>,
    fresh: impl FnOnce() -> Result<String>,
) -> Result<(u16, Value)> {
    authorize(actor, r.headers())?;
    let path = r.uri().path();
    if path.contains('%') || r.uri().query() == Some("") {
        return Err(Error::Validation(
            "Use a plain CodeCatalyst REST path and body.",
        ));
    }
    let parts: Vec<_> = path.split('/').collect();
    let tail = parts
        .strip_prefix(&["", "v1", "spaces"])
        .ok_or(Error::Unsupported)?;
    let method = r.method().as_str();
    let query = r.uri().query();
    let fields;
    let token;
    let op = match (method, tail) {
        ("POST", []) => {
            fields = body(r, &["nextToken"])?;
            Operation::ListSpaces(fields.next_token.as_deref())
        }
        ("GET", [_]) => {
            no_body(r)?;
            Operation::GetSpace
        }
        ("PATCH", [_]) => {
            fields = body(r, &["description"])?;
            Operation::UpdateSpace(
                fields
                    .description
                    .as_deref()
                    .ok_or(Error::Validation("Provide a description to update."))?,
            )
        }
        ("DELETE", [_]) => {
            no_body(r)?;
            Operation::DeleteSpace
        }
        ("POST", [_, "projects"]) => {
            fields = body(r, &["nextToken", "maxResults"])?;
            Operation::List {
                limit: fields.max_results,
                token: fields.next_token.as_deref(),
            }
        }
        ("PUT", [_, "projects"]) => {
            fields = body(r, &["displayName", "description"])?;
            Operation::Create {
                display: fields.display_name.as_deref().ok_or(Error::Validation(
                    "Provide a project displayName of 3 to 63 characters.",
                ))?,
                description: fields.description.as_deref().unwrap_or_default(),
            }
        }
        ("GET", [_, "projects", project]) => {
            no_body(r)?;
            Operation::Get(project)
        }
        ("PATCH", [_, "projects", project]) => {
            fields = body(r, &["description"])?;
            Operation::Update {
                project,
                description: fields
                    .description
                    .as_deref()
                    .ok_or(Error::Validation("Provide a description to update."))?,
            }
        }
        ("DELETE", [_, "projects", project]) => {
            no_body(r)?;
            Operation::Delete(project)
        }
        ("POST", [_, "projects", project, "workflows"]) => {
            if !r.body().is_empty() {
                // Only an empty JSON object is permitted for the optional workflow payload.
                body(r, &[])?;
            }
            let (limit, next) = workflow_query(query)?;
            token = next;
            Operation::ListWorkflows {
                project,
                limit,
                token: token.as_deref(),
            }
        }
        ("GET", [_, "projects", project, "workflows", id]) => {
            no_body(r)?;
            Operation::GetWorkflow { project, id }
        }
        _ => return Err(Error::Unsupported),
    };
    if query.is_some() && !matches!(op, Operation::ListWorkflows { .. }) {
        return Err(Error::Validation("Unexpected query."));
    }
    let status = if matches!(op, Operation::Create { .. }) {
        201
    } else {
        200
    };
    let result = execute(
        db,
        cancelled,
        actor,
        r.headers(),
        tail.first().copied().unwrap_or_default(),
        op,
        fresh,
    )?;
    Ok((status, result))
}
pub fn serve(
    db: &mut Connection,
    cancelled: impl FnOnce() -> bool,
    actor: &Actor<'_>,
    r: &Request<Vec<u8>>,
    fresh: impl FnOnce() -> Result<String>,
) -> Response<Vec<u8>> {
    let mut builder = Response::builder().header("content-type", "application/json");
    let (status, value) = match dispatch(db, cancelled, actor, r, fresh) {
        Ok(result) => result,
        Err(e) => {
            let (status, kind, message) = match e {
                Error::Denied => (
                    403,
                    "AccessDeniedException",
                    "Select the authenticated local operator without cloud credentials.",
                ),
                Error::Validation(message) => (400, "ValidationException", message),
                Error::Invalid => (400, "ValidationException", "Invalid CodeCatalyst fixture."),
                Error::Missing => (
                    404,
                    "ResourceNotFoundException",
                    "The requested CodeCatalyst resource does not exist.",
                ),
                Error::SpaceNotEmpty => (
                    409,
                    "ConflictException",
                    "Delete the projects before deleting this space.",
                ),
                Error::Conflict => (
                    409,
                    "ConflictException",
                    "A project with this name already exists in this space.",
                ),
                Error::Quota => (
                    402,
                    "ServiceQuotaExceededException",
                    "A space can have at most 100 projects.",
                ),
                Error::Internal | Error::Cancelled => (
                    500,
                    "InternalServerException",
                    "CodeCatalyst state operation failed.",
                ),
                Error::Unsupported => (
                    501,
                    "UnsupportedOperationException",
                    "This CodeCatalyst operation is not supported.",
                ),
            };
            builder = builder.header("x-amzn-errortype", kind);
            (status, json!({"message":message}))
        }
    };
    let mut bytes = value.to_string().into_bytes();
    bytes.push(b'\n');
    builder
        .status(status)
        .body(bytes)
        .expect("static CodeCatalyst response")
}
