//! Read-only projects.locations methods. Job routes remain unregistered.
use crate::{OWNER, PROJECT};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use http::{Request, Response};
use serde_json::{Value, json};
use tenka_sim_rules::gcp::scheduler_locations as rules;

pub fn capabilities() -> Value {
    json!({"project":PROJECT,"locations":rules::REGIONS,"console":false,
        "endpoint":"/_simulator/providers/gcp/cloudscheduler/v1",
        "methods":["projects.locations.get","projects.locations.list"]})
}

fn location(id: &str) -> Value {
    json!({"name":format!("projects/{PROJECT}/locations/{id}"),"locationId":id,
        "labels":{"cloud.googleapis.com/region":id}})
}

fn route(req: &Request<Vec<u8>>) -> Option<(&str, Option<&str>)> {
    if req.method() != "GET" {
        return None;
    }
    let path = req
        .uri()
        .path()
        .strip_prefix("/cloudscheduler/v1/projects/")?;
    let (project, resource) = path.split_once('/')?;
    if project.is_empty() {
        return None;
    }
    if resource == "locations" {
        return Some((project, None));
    }
    let id = resource.strip_prefix("locations/")?;
    (!id.contains(['/', ':'])).then_some((project, Some(id)))
}

pub fn handles(req: &Request<Vec<u8>>) -> bool {
    route(req).is_some()
}

fn list(size: usize, last: &[u8]) -> Value {
    let mut regions = rules::REGIONS;
    regions.sort_unstable();
    let start = regions.partition_point(|id| id.as_bytes() <= last);
    let end = (start + size).min(regions.len());
    let mut result = json!({});
    if start < end {
        result["locations"] =
            Value::Array(regions[start..end].iter().map(|id| location(id)).collect());
        if end < regions.len() {
            result["nextPageToken"] =
                Value::String(URL_SAFE_NO_PAD.encode(format!("locations\n{}", regions[end - 1])));
        }
    }
    result
}

fn reply(code: u16, value: Value) -> Response<Vec<u8>> {
    Response::builder()
        .status(code)
        .header("Content-Type", "application/json; charset=UTF-8")
        .body(format!("{value}\n").into_bytes())
        .expect("fixed HTTP headers")
}
fn error(code: u16, status: &str, message: &str) -> Response<Vec<u8>> {
    reply(
        code,
        json!({"error":{"code":code,"status":status,"message":message}}),
    )
}

fn page(req: &Request<Vec<u8>>, list: bool) -> Result<(usize, Vec<u8>), String> {
    let mut seen = std::collections::BTreeSet::new();
    let mut size = String::new();
    let mut token = String::new();
    let raw = req.uri().query().unwrap_or_default().as_bytes();
    if raw.contains(&b';')
        || raw.iter().enumerate().any(|(i, b)| {
            *b == b'%'
                && !raw
                    .get(i + 1..i + 3)
                    .is_some_and(|s| s.iter().all(u8::is_ascii_hexdigit))
        })
    {
        return Err("Malformed query parameters.".into());
    }
    for (key, value) in form_urlencoded::parse(raw) {
        if !seen.insert(key.clone()) {
            return Err(format!("Query parameter {key} must appear once."));
        }
        match key.as_ref() {
            "prettyPrint" => {}
            "alt" | "$alt" if matches!(value.as_ref(), "json" | "json;enum-encoding=int") => {}
            "pageSize" if list => size = value.into_owned(),
            "pageToken" if list => token = value.into_owned(),
            _ => {
                return Err(format!(
                    "Query parameter {:?} is not supported by this method of the simulator.",
                    key.chars().take(64).collect::<String>()
                ));
            }
        }
    }
    if req.body().len() > 1 {
        return Err("The request body is larger than the limit of this method, 0 bytes, or could not be read.".into());
    }
    if !req.body().trim_ascii().is_empty() {
        return Err("The request body must be empty.".into());
    }
    let size = rules::page_size(&size)?;
    let last = if token.is_empty() {
        Vec::new()
    } else {
        let bad = "The page token is not one of this list.";
        let raw = URL_SAFE_NO_PAD.decode(token).map_err(|_| bad)?;
        raw.strip_prefix(b"locations\n").ok_or(bad)?.to_vec()
    };
    Ok((size, last))
}

pub fn handle(actor: &str, req: &Request<Vec<u8>>) -> Response<Vec<u8>> {
    let Some((project, id)) = route(req) else {
        return error(
            501,
            "UNIMPLEMENTED",
            "The simulator does not serve this Cloud Scheduler method.",
        );
    };
    if actor != OWNER || project != PROJECT {
        let permission = if id.is_some() {
            "cloudscheduler.locations.get"
        } else {
            "cloudscheduler.locations.list"
        };
        let mut res = error(
            403,
            "PERMISSION_DENIED",
            &format!(
                "Permission {permission} denied on the project: The local project owner is required."
            ),
        );
        res.headers_mut().insert(
            "X-Simulator-GCP-Permission",
            http::HeaderValue::from_static(permission),
        );
        return res;
    }
    let invalid = |message: &str| error(400, "INVALID_ARGUMENT", message);
    let id = match id
        .map(|raw| percent_encoding::percent_decode_str(raw).decode_utf8())
        .transpose()
    {
        Ok(id) => id,
        Err(_) => return invalid("Invalid path."),
    };
    if id
        .as_deref()
        .is_some_and(|region| !rules::REGIONS.contains(&region))
    {
        return invalid(&format!(
            "The simulator serves Cloud Scheduler only in {}.",
            rules::REGIONS.join(", ")
        ));
    }
    match page(req, id.is_none()) {
        Err(reason) => invalid(&reason),
        Ok((size, last)) => reply(
            200,
            match id {
                Some(region) => location(&region),
                None => list(size, &last),
            },
        ),
    }
}
