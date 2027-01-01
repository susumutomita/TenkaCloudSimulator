//! Only the two location reads of the App Engine Admin API.
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use http::{Request, Response};
use serde_json::{Value, json};
use std::{collections::BTreeMap, sync::LazyLock};
use tenka_sim_rules::gcp::{
    OWNER, PROJECT,
    appengine_locations::{LOCATIONS, Location, page_size},
};

static MODEL: LazyLock<Value> = LazyLock::new(|| {
    serde_json::from_str(include_str!(
        "../../../../../internal/gcp/appengine/model.json"
    ))
    .expect("pinned App Engine model")
});
const LIST: &str = "apps.locations.list";
const GET: &str = "apps.locations.get";

pub fn capabilities() -> Value {
    let locations: Vec<_> = LOCATIONS
        .iter()
        .map(|l| {
            json!({"locationId":l.id,"regionId":l.region_id,
               "region":l.region,"displayName":l.display})
        })
        .collect();
    json!({"service":"App Engine","api":"appengine.v1","project":PROJECT,"console":false,
           "endpoint":"/_simulator/providers/gcp/appengine/","methods":[GET,LIST],
           "officialMethods":MODEL["routes"].as_object().map_or(0,|m|m.len()),"locations":locations})
}

fn resource(l: &Location) -> Value {
    json!({"name":format!("apps/{PROJECT}/locations/{}",l.id),"locationId":l.id,"displayName":l.display,
           "labels":{"cloud.googleapis.com/region":l.region},
           "metadata":{"@type":"type.googleapis.com/google.appengine.v1.LocationMetadata",
           "standardEnvironmentAvailable":true,"flexibleEnvironmentAvailable":false,"searchApiAvailable":false}})
}

fn list(query: &BTreeMap<String, String>) -> Result<Value, &'static str> {
    let param = |name: &str| query.get(name).map_or("", String::as_str);
    if !param("filter").is_empty() || !param("extraLocationTypes").is_empty() {
        return Err(
            "filter and extraLocationTypes are not supported by the local App Engine simulator.",
        );
    }
    let size = page_size(param("pageSize"))?;
    let token = param("pageToken");
    let after = URL_SAFE_NO_PAD
        .decode(token)
        .map_err(|_| "Invalid page token.")?;
    if after.len() > 256 || (!token.is_empty() && after.is_empty()) {
        return Err("Invalid page token.");
    }
    let start = LOCATIONS.partition_point(|l| l.id.as_bytes() <= after.as_slice());
    let end = (start + size).min(LOCATIONS.len());
    let mut body =
        json!({"locations":LOCATIONS[start..end].iter().map(resource).collect::<Vec<_>>()});
    if end < LOCATIONS.len() {
        body["nextPageToken"] = Value::String(URL_SAFE_NO_PAD.encode(LOCATIONS[end - 1].id));
    }
    Ok(body)
}

fn reply(code: u16, body: Value) -> Response<Vec<u8>> {
    Response::builder()
        .status(code)
        .header("Content-Type", "application/json; charset=UTF-8")
        .body(body.to_string().into_bytes())
        .expect("fixed headers")
}
fn error(code: u16, status: &str, message: &str) -> Response<Vec<u8>> {
    reply(
        code,
        json!({"error":{"code":code,"status":status,"message":message}}),
    )
}

pub fn handle(actor: &str, req: &Request<Vec<u8>>) -> Option<Response<Vec<u8>>> {
    let raw = req
        .uri()
        .path()
        .strip_prefix("/appengine/")?
        .trim_end_matches('/');
    let parts = raw
        .split('/')
        .take(6)
        .map(|s| percent_encoding::percent_decode_str(s).decode_utf8().ok())
        .collect::<Option<Vec<_>>>()?;
    let parts: Vec<&str> = parts.iter().map(|s| s.as_ref()).collect();
    let (project, id) = match parts.as_slice() {
        ["v1", "apps", p, "locations"] => (*p, None),
        ["v1", "apps", p, "locations", id] if !id.contains(':') => (*p, Some(*id)),
        _ => return None,
    };
    let method = if id.is_some() { GET } else { LIST };
    if project.is_empty() || MODEL["methods"][method]["httpMethod"] != req.method().as_str() {
        return None;
    }
    if actor.is_empty() {
        return Some(error(
            401,
            "UNAUTHENTICATED",
            "An authenticated exercise actor is required by this provider.",
        ));
    }
    if actor != OWNER || project != PROJECT {
        return Some(error(
            403,
            "PERMISSION_DENIED",
            "The caller does not have permission. Only the configured local project owner may manage this App Engine application; this is not Google IAM.",
        ));
    }
    let invalid = |msg: &str| Some(error(400, "INVALID_ARGUMENT", msg));
    let mut query = BTreeMap::new();
    for (key, value) in form_urlencoded::parse(req.uri().query().unwrap_or_default().as_bytes()) {
        let system = matches!(
            key.as_ref(),
            "alt"
                | "prettyPrint"
                | "$.xgafv"
                | "key"
                | "quotaUser"
                | "access_token"
                | "oauth_token"
                | "upload_protocol"
                | "uploadType"
                | "callback"
                | "fields"
        );
        if !system && MODEL["methods"][method]["parameters"][key.as_ref()]["location"] != "query" {
            return invalid(&format!("Unknown query parameter {key}."));
        }
        if query.insert(key.to_string(), value.into_owned()).is_some() {
            return invalid(&format!("Query parameter {key} must appear once."));
        }
    }
    if !req.body().is_empty() {
        return invalid("This method takes no request body.");
    }
    if let Some(id) = id {
        return Some(match LOCATIONS.iter().find(|l| l.id == id) {
            Some(l) => reply(200, resource(l)),
            None => error(
                404,
                "NOT_FOUND",
                &format!("Location {id} is not available to this application."),
            ),
        });
    }
    match list(&query) {
        Ok(body) => Some(reply(200, body)),
        Err(reason) => invalid(reason),
    }
}
