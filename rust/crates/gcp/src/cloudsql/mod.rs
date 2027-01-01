//! The Cloud SQL Admin API v1 for the configuration of instances and of what
//! they should hold. There is no database server. A password is checked and
//! dropped while the request is decoded.
use crate::front::{Values, parameters};
use crate::{OWNER, PROJECT};
use http::{HeaderValue, Request, Response};
use percent_encoding::percent_decode_str;
use rusqlite::{Connection, Transaction};
use serde_json::{Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::cloudsql::{self as rules, Collection, Error, error, invalid};

mod children;
mod fields;
mod instances;
mod operations;
mod reference;

const PREFIX: &str = "/sqladmin/v1/";
/// The root of the links in the resources.
const ROOT: &str = "https://sqladmin.googleapis.com/v1/projects/";
const REGIONS: [&str; 5] = [
    "us-central1",
    "us-east1",
    "us-west1",
    "europe-west1",
    "asia-northeast1",
];
const MOST_BODY: usize = 64 << 10;

/// A served method: its HTTP method and path with a star for every ID, its name
/// in the discovery document, the IAM permissions that it requires, the query
/// parameters that it reads, and whether it has a body.
type Method = (
    &'static str,
    &'static str,
    &'static str,
    &'static [&'static str],
    bool,
);
const PAGING: &[&str] = &["maxResults", "pageToken"];
#[rustfmt::skip]
const METHODS: &[Method] = &[
    ("GET flags", "flags.list", "", &["databaseVersion"], false),
    ("GET projects/*/tiers", "tiers.list", "", &[], false),
    ("POST projects/*/instances", "instances.insert", "cloudsql.instances.create", &[], true),
    ("GET projects/*/instances", "instances.list", "cloudsql.instances.list", PAGING, false),
    ("GET projects/*/instances/*", "instances.get", "cloudsql.instances.get", &[], false),
    ("PATCH projects/*/instances/*", "instances.patch", "cloudsql.instances.get, cloudsql.instances.update", &[], true),
    ("DELETE projects/*/instances/*", "instances.delete", "cloudsql.instances.delete", &[], false),
    ("POST projects/*/instances/*/databases", "databases.insert", "cloudsql.databases.create", &[], true),
    ("GET projects/*/instances/*/databases", "databases.list", "cloudsql.databases.list", &[], false),
    ("GET projects/*/instances/*/databases/*", "databases.get", "cloudsql.databases.get", &[], false),
    ("DELETE projects/*/instances/*/databases/*", "databases.delete", "cloudsql.databases.delete", &[], false),
    ("POST projects/*/instances/*/users", "users.insert", "cloudsql.users.create", &[], true),
    ("GET projects/*/instances/*/users", "users.list", "cloudsql.users.list", &[], false),
    ("GET projects/*/instances/*/users/*", "users.get", "cloudsql.users.get", &["host"], false),
    ("DELETE projects/*/instances/*/users", "users.delete", "cloudsql.users.delete", &["name", "host"], false),
    ("POST projects/*/instances/*/backupRuns", "backupRuns.insert", "cloudsql.backupRuns.create", &[], true),
    ("GET projects/*/instances/*/backupRuns", "backupRuns.list", "cloudsql.backupRuns.list", PAGING, false),
    ("GET projects/*/instances/*/backupRuns/*", "backupRuns.get", "cloudsql.backupRuns.get", &[], false),
    ("DELETE projects/*/instances/*/backupRuns/*", "backupRuns.delete", "cloudsql.backupRuns.delete", &[], false),
    ("GET projects/*/operations", "operations.list", "cloudsql.instances.list", &["instance", "maxResults", "pageToken"], false),
    ("GET projects/*/operations/*", "operations.get", "cloudsql.instances.get", &[], false),
];

/// Why an operation has no answer.
struct Fault(Error);
type Result<T> = std::result::Result<T, Fault>;

fn broken() -> Fault {
    Fault(error(
        500,
        "internalError",
        "The local Cloud SQL operation did not complete.",
    ))
}
impl From<Error> for Fault {
    fn from(error: Error) -> Self {
        Self(error)
    }
}
impl From<rusqlite::Error> for Fault {
    fn from(_: rusqlite::Error) -> Self {
        broken()
    }
}
impl From<serde_json::Error> for Fault {
    fn from(_: serde_json::Error) -> Self {
        broken()
    }
}

pub fn owns(path: &str) -> bool {
    path.starts_with("/sqladmin/")
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    let mut methods: Vec<&str> = METHODS.iter().map(|m| m.1).collect();
    methods.sort_unstable();
    Ok(Some(json!({
        "console": true, "project": PROJECT, "regions": REGIONS,
        "endpoint": "/_simulator/providers/gcp/sqladmin/v1",
        "reference": "/_simulator/docs/gcp-cloudsql.html", "methods": methods,
    })))
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    selected: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let mut permission = None;
    let answer = admit(selected, request, &mut permission)
        .map_err(Fault::from)
        .and_then(|(method, ids, query, body)| {
            let tx = db.transaction()?;
            let call = Call {
                tx: &tx,
                host,
                now: host.unix_nanos(),
                ids,
                query,
                body,
            };
            let answer = call.answer(method)?;
            tx.commit()?;
            Ok(answer)
        });
    let (code, body) = match answer {
        Ok(body) => (200, body),
        Err(Fault(Error {
            code,
            reason,
            message,
        })) => (
            code,
            json!({"error": {"code": code, "message": message,
                "errors": [{"domain": "global", "reason": reason, "message": message}]}}),
        ),
    };
    let mut response = Response::builder()
        .status(code)
        .header("content-type", "application/json; charset=utf-8")
        .body(format!("{body}\n").into_bytes())
        .expect("fixed headers");
    if let Some(permission) = permission {
        response.headers_mut().insert(
            "x-simulator-gcp-permission",
            HeaderValue::from_static(permission),
        );
    }
    response
}

/// The name of the method, the IDs of the path after the project, the query and
/// the body of an authorized request. permission is the one of a served method.
type Admitted<'a> = (&'static str, Vec<String>, Values, &'a [u8]);

fn admit<'a>(
    selected: &str,
    request: &'a Request<Vec<u8>>,
    permission: &mut Option<&'static str>,
) -> std::result::Result<Admitted<'a>, Error> {
    let path = request.uri().path();
    let mut key = format!("{} ", request.method());
    let mut ids = Vec::new();
    let parts = path.strip_prefix(PREFIX).unwrap_or(path).split('/');
    for (at, part) in parts.enumerate() {
        if at > 0 {
            key.push('/');
        }
        if at % 2 == 0 {
            key.push_str(part);
        } else {
            key.push('*');
            ids.push(percent_decode_str(part).decode_utf8_lossy().into_owned());
        }
    }
    let &(_, name, needed, known, has_body) =
        METHODS.iter().find(|m| m.0 == key).ok_or_else(|| {
            error(
                501,
                "notImplemented",
                "The simulator does not serve this Cloud SQL Admin API method.",
            )
        })?;
    *permission = Some(needed);
    let is_project = ids.first().is_none_or(|id| id == PROJECT.get());
    rules::authorize(needed, is_project, selected == OWNER.get())?;
    if !ids.is_empty() {
        ids.remove(0);
    }
    let query = query(request.uri().query().unwrap_or_default(), known)?;
    let body = body(request, has_body)?;
    Ok((name, ids, query, body))
}

fn query(raw: &str, known: &[&str]) -> std::result::Result<Values, Error> {
    let values = parameters(raw).ok_or_else(|| invalid("Malformed query parameters."))?;
    for (name, given) in &values {
        let common = name == "prettyPrint" || name == "alt" && given[0] == "json";
        if given.len() != 1 || !common && !known.contains(&name.as_str()) {
            return Err(invalid(format!(
                "Query parameter {} is repeated or not supported by this method of the simulator.",
                rules::quoted(name, usize::MAX, fields::UNICODE)
            )));
        }
    }
    Ok(values)
}

fn body(request: &Request<Vec<u8>>, has_body: bool) -> std::result::Result<&[u8], Error> {
    let raw = request.body().as_slice();
    if raw.len() > MOST_BODY {
        return Err(invalid(
            "The request body is larger than 64 KiB or could not be read.",
        ));
    }
    let body =
        std::str::from_utf8(raw).map_or_else(|_| raw.trim_ascii(), |text| text.trim().as_bytes());
    if body.is_empty() {
        return Ok(body);
    }
    if !has_body {
        return Err(invalid("The request body must be empty."));
    }
    let is_json = request
        .headers()
        .get("content-type")
        .and_then(|value| value.to_str().ok())
        .and_then(tenka_sim_wire::local::content_type)
        .is_some_and(|(kind, _)| kind == "application/json");
    if !is_json {
        return Err(invalid("The request body must be application/json."));
    }
    Ok(body)
}

/// An admitted request in its transaction.
struct Call<'a> {
    tx: &'a Transaction<'a>,
    host: &'a dyn Host,
    now: i128,
    ids: Vec<String>,
    query: Values,
    body: &'a [u8],
}

impl Call<'_> {
    fn answer(&self, method: &str) -> Result<Value> {
        let (collection, verb) = method.split_once('.').ok_or_else(broken)?;
        match (Collection::named(collection), verb) {
            (Some(of), "insert") => self.insert_child(of),
            (Some(of), "list") => self.list_children(of),
            (Some(of), "get") => self.get_child(of),
            (Some(of), "delete") => self.delete_child(of),
            _ => match method {
                "flags.list" => self.flags(),
                "tiers.list" => Ok(reference::tiers()),
                "instances.insert" => self.insert_instance(),
                "instances.list" => self.list_instances(),
                "instances.get" => self.instance()?.show(),
                "instances.patch" => self.patch_instance(),
                "instances.delete" => self.delete_instance(),
                "operations.list" => self.list_operations(),
                "operations.get" => self.get_operation(),
                _ => Err(broken()),
            },
        }
    }
}
