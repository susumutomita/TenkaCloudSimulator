//! Links of Cloud Storage buckets to the Firebase project (firebasestorage
//! v1beta). A link hangs on the row of its bucket: without the link the bucket
//! and its objects stay, and a deleted bucket takes its link with it.
use crate::front::{
    Fault, Result, Values, empty, fault, first, missing, one, parameters, plain, unserved, wrong,
};
use crate::{NUMBER, OWNER, PROJECT};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use http::{Request, Response};
use rusqlite::{Connection, Transaction, params};
use serde_json::{Map, Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::ENVIRONMENT;

pub fn owns(path: &str) -> bool {
    path.starts_with("/firebasestorage/") || refusal(path).is_some()
}

/// The neighbouring APIs of Firebase that a client may try here.
fn refusal(path: &str) -> Option<Fault> {
    let message = if path.starts_with("/firebasestorage/v0/") {
        "The object API of the Firebase client SDKs decides access with Security Rules, which the simulator does not evaluate. Read and write objects with the Cloud Storage JSON API."
    } else if path.starts_with("/firebaserules/") {
        "Firebase Security Rules are not served. The simulator stores and evaluates no rules."
    } else if path.starts_with("/firebase/") {
        "The Firebase Management API is not served. The operator registers the project with --enable-firebase-storage."
    } else {
        return None;
    };
    Some(unserved(message))
}

/// Registers the project. A later start without the option keeps it.
pub fn bind(tx: &Transaction<'_>) -> rusqlite::Result<()> {
    tx.execute(
        "INSERT INTO gcp_firebase_projects(environment,project) VALUES(?,?) ON CONFLICT DO NOTHING",
        [ENVIRONMENT, PROJECT.get()],
    )?;
    Ok(())
}

fn enabled(db: &Connection) -> rusqlite::Result<bool> {
    db.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_firebase_projects WHERE environment=? AND project=?)",
        [ENVIRONMENT, PROJECT.get()],
        |r| r.get(0),
    )
}

pub fn capabilities(db: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(enabled(db)?.then(|| {
        json!({
            "console": true, "project": PROJECT, "projectNumber": NUMBER,
            "endpoint": "/_simulator/providers/gcp/firebasestorage/v1beta",
            "methods": ["projects.buckets.addFirebase", "projects.buckets.get", "projects.buckets.list", "projects.buckets.removeFirebase"],
            "reference": "/_simulator/docs/gcp-firebase-storage.html",
        })
    }))
}

struct Call<'a> {
    method: &'static str,
    bucket: &'a str,
}

/// The call, and whether the path names another project.
fn route<'a>(method: &str, path: &'a str) -> (Result<Call<'a>>, bool) {
    if let Some(refusal) = refusal(path) {
        return (Err(refusal), false);
    }
    let unknown = || missing("The Firebase Storage API v1beta has no such method.");
    let parts: Vec<&str> = path
        .strip_prefix("/firebasestorage/v1beta/")
        .unwrap_or("")
        .split('/')
        .collect();
    let (project, rest) = match parts.as_slice() {
        ["projects", project, rest @ ..] if (1..=2).contains(&rest.len()) => (*project, rest),
        _ => return (Err(unknown()), false),
    };
    let call = match rest {
        ["defaultBucket"] => Err(unserved(
            "The default bucket is not served. Create a bucket with the Cloud Storage JSON API and link it with projects.buckets.addFirebase.",
        )),
        ["buckets"] if method == "GET" => Ok(Call {
            method: "list",
            bucket: "",
        }),
        ["buckets", name] => match (method, name.split_once(':')) {
            ("GET", None) => Ok(Call {
                method: "get",
                bucket: name,
            }),
            ("POST", Some((bucket, "addFirebase"))) => Ok(Call {
                method: "addFirebase",
                bucket,
            }),
            ("POST", Some((bucket, "removeFirebase"))) => Ok(Call {
                method: "removeFirebase",
                bucket,
            }),
            _ => Err(unknown()),
        },
        _ => Err(unknown()),
    };
    (call, !crate::is_ours(project))
}

fn options(raw: &str, method: &str) -> Result<Values> {
    let values = parameters(raw).ok_or_else(|| wrong("Malformed query parameters."))?;
    for (name, items) in &values {
        let [value] = items.as_slice() else {
            return Err(wrong("Do not repeat query parameters."));
        };
        let known = match name.as_str() {
            "alt" | "$alt" => value == "json",
            "prettyPrint" => true,
            "pageSize" | "pageToken" => method == "list",
            _ => false,
        };
        if !known {
            return Err(wrong("Unsupported query parameter or value."));
        }
    }
    Ok(values)
}

/// The requests have no fields: no body or an empty object.
fn is_empty(body: &[u8]) -> bool {
    body.len() <= 4 << 10
        && (crate::front::blank(body)
            || serde_json::from_slice::<Map<String, Value>>(body).is_ok_and(|m| m.is_empty()))
}

/// Google names the bucket by the number of the project.
fn resource(bucket: &str) -> Value {
    json!({"name": format!("projects/{NUMBER}/buckets/{bucket}")})
}

fn unlinked() -> Fault {
    missing("The bucket is not linked to the Firebase project.")
}

/// A token holds the page size that it was issued for, because Google wants
/// the other parameters to stay the same.
fn list(tx: &Transaction<'_>, values: &Values) -> Result<Value> {
    let mut size = 50;
    let given = first(values, "pageSize");
    if !given.is_empty() {
        let n: i32 = given
            .parse()
            .ok()
            .filter(|n| *n >= 0)
            .ok_or_else(|| wrong("Invalid pageSize."))?;
        if n > 0 {
            size = n.min(100) as usize;
        }
    }
    let issued = format!("{size}/");
    let token = first(values, "pageToken");
    let mut after = String::new();
    if !token.is_empty() {
        after = URL_SAFE_NO_PAD
            .decode(token)
            .ok()
            .and_then(|raw| String::from_utf8(raw).ok())
            .and_then(|text| text.strip_prefix(&issued).map(String::from))
            .filter(|last| !last.is_empty())
            .ok_or_else(|| wrong("The page token belongs to a different list request."))?;
    }
    let mut buckets = tx
        .prepare("SELECT bucket FROM gcp_firebase_storage_links WHERE environment=? AND bucket>? ORDER BY bucket LIMIT ?")?
        .query_map(params![ENVIRONMENT, after, size as i64 + 1], |r| r.get::<_, String>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut reply = json!({});
    if buckets.len() > size {
        buckets.truncate(size);
        let last = buckets.last().map_or("", String::as_str);
        reply["nextPageToken"] = URL_SAFE_NO_PAD.encode(format!("{issued}{last}")).into();
    }
    reply["buckets"] = buckets.iter().map(|b| resource(b)).collect();
    Ok(reply)
}

fn answer(db: &mut Connection, subject: &str, request: &Request<Vec<u8>>) -> Result<Value> {
    let (call, foreign) = route(request.method().as_str(), request.uri().path());
    if foreign || subject != OWNER {
        let mut message =
            "Only the owner of the configured project has access, and only to that project."
                .to_owned();
        if let Ok(call) = &call {
            message = format!(
                "Permission firebasestorage.buckets.{} denied on the project: {message}",
                call.method
            );
        }
        return Err(fault(403, "PERMISSION_DENIED", message));
    }
    let Call { method, bucket } = call?;
    if !enabled(db)? {
        return Err(fault(
            403,
            "PERMISSION_DENIED",
            "Cloud Storage for Firebase is not enabled for this project. The operator registers the project with --enable-firebase-storage.",
        ));
    }
    let values = options(request.uri().query().unwrap_or(""), method)?;
    if !is_empty(request.body()) {
        return Err(wrong("The request body must be empty."));
    }
    let tx = db.transaction()?;
    let reply = match method {
        "list" => list(&tx, &values)?,
        "get" => {
            let linked: bool = tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM gcp_firebase_storage_links WHERE environment=? AND bucket=?)",
                [ENVIRONMENT, bucket],
                |r| r.get(0),
            )?;
            if !linked {
                return Err(unlinked());
            }
            resource(bucket)
        }
        "addFirebase" => {
            let exists: bool = tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM gcp_storage_buckets WHERE environment=? AND name=? AND project=?)",
                [ENVIRONMENT, bucket, PROJECT.get()],
                |r| r.get(0),
            )?;
            if !exists {
                return Err(missing(
                    "The project has no Cloud Storage bucket of this name.",
                ));
            }
            tx.execute(
                "INSERT INTO gcp_firebase_storage_links(environment,bucket) VALUES(?,?) ON CONFLICT DO NOTHING",
                [ENVIRONMENT, bucket],
            )?;
            resource(bucket)
        }
        _ => {
            let gone = tx.execute(
                "DELETE FROM gcp_firebase_storage_links WHERE environment=? AND bucket=?",
                [ENVIRONMENT, bucket],
            )?;
            if gone == 0 {
                return Err(unlinked());
            }
            one(gone)?;
            empty()
        }
    };
    tx.commit()?;
    Ok(reply)
}

pub fn handle(
    db: &mut Connection,
    _: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    plain(
        answer(db, subject, request),
        "The local operation could not be completed.",
    )
}
