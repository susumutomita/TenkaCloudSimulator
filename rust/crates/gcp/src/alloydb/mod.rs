//! Bounded AlloyDB metadata adapter. Resource and completed operation commit together.
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use tenka_sim_core::{Host, id::random_hex};
use tenka_sim_rules::gcp::{
    NUMBER, OWNER, PROJECT,
    alloydb::*,
    rest::{Method, Project},
};
use tenka_sim_wire::google_azure_json::{Protocol, Shape};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

#[derive(Clone, Copy)]
/// HTTP code, Google's name of the reason, and the text for the reader.
struct Error(u16, &'static str, &'static str);
const INVALID: Error = Error(
    400,
    "INVALID_ARGUMENT",
    "The request is not valid, or uses a field that the simulator does not support.",
);
const INTERNAL: Error = Error(500, "INTERNAL", "The local operation did not complete.");
const UNSERVED: Error = Error(
    501,
    "UNIMPLEMENTED",
    "The simulator does not serve this method.",
);
const FULL: Error = Error(
    429,
    "RESOURCE_EXHAUSTED",
    "The local limit of this exercise is reached.",
);
const MISSING: Error = Error(404, "NOT_FOUND", "The requested resource was not found.");
type Result<T> = std::result::Result<T, Error>;
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        INTERNAL
    }
}
fn parse(text: String) -> Result<Value> {
    serde_json::from_str(&text).map_err(|_| INTERNAL)
}
fn next(tx: &Transaction<'_>) -> Result<i64> {
    Ok(tx.query_row(
        "UPDATE gcp_catalog_sequence SET next=next+1 WHERE id=1 AND
             next<9223372036854775807 RETURNING next-1",
        [],
        |r| r.get(0),
    )?)
}
fn find(tx: &Transaction<'_>, name: &str) -> Result<Option<Value>> {
    tx.query_row(
        "SELECT document FROM gcp_catalog_resources WHERE api='alloydb' AND name=?",
        [name],
        |r| r.get(0),
    )
    .optional()?
    .map(parse)
    .transpose()
}
fn list(tx: &Transaction<'_>, parent: &str, kind: &str) -> Result<Value> {
    let (sql, bindings): (&str, &[&str]) = if kind == "operations" {
        (
            "SELECT document FROM gcp_catalog_operations WHERE api='alloydb' AND
             scope=? ORDER BY seq LIMIT 101",
            &[parent],
        )
    } else {
        (
            "SELECT document FROM gcp_catalog_resources WHERE api='alloydb' AND
             parent=? AND collection=? ORDER BY seq LIMIT 101",
            &[parent, kind],
        )
    };
    let mut stmt = tx.prepare(sql)?;
    let mut items = vec![];
    for item in stmt.query_map(rusqlite::params_from_iter(bindings), |r| r.get(0))? {
        if items.len() == 100 {
            return Err(UNSERVED);
        }
        items.push(parse(item?)?);
    }
    Ok(json!({(kind):items}))
}
fn operation(
    tx: &Transaction<'_>,
    host: &dyn Host,
    scope: &str,
    mut doc: Value,
    ty: &str,
) -> Result<Value> {
    let name = format!(
        "{scope}/operations/operation-{}",
        random_hex::<10>(host).map_err(|_| INTERNAL)?
    );
    if doc.is_null() {
        doc = json!({"@type":"type.googleapis.com/google.protobuf.Empty"});
    } else {
        doc["@type"] = json!(format!("type.googleapis.com/google.cloud.alloydb.v1.{ty}"));
    }
    let op = json!({"name":name,"done":true,"response":doc});
    if tx.query_row("SELECT count(*) FROM gcp_catalog_operations", [], |r| {
        r.get::<_, i64>(0)
    })? >= 10000
        && tx.execute(
            "DELETE FROM gcp_catalog_operations WHERE name=(SELECT name FROM
             gcp_catalog_operations WHERE name NOT IN (SELECT operation FROM
             gcp_catalog_waiting) ORDER BY seq LIMIT 1)",
            [],
        )? != 1
    {
        return Err(FULL);
    }
    tx.execute(
        "INSERT INTO gcp_catalog_operations VALUES('alloydb',?,?,?,?)",
        params![name, scope, op.to_string(), next(tx)?],
    )?;
    Ok(op)
}
fn payload(kind: &str, body: &[u8]) -> Result<Value> {
    use Shape::*;
    if body.len() > 256 * 1024 {
        return Err(INVALID);
    }
    let fields: &[(&str, Shape<'_>)] = match kind {
        "clusters" => &[
            ("state", Text),
            ("network", Text),
            ("networkConfig", Object(&[("network", Text)])),
            ("displayName", Text),
            ("labels", Map(&Text)),
        ],
        "instances" => &[("instanceType", Text), ("labels", Map(&Text))],
        "users" => &[("databaseRoles", List(&Text))],
        _ => return Err(UNSERVED),
    };
    let mut doc = Protocol::Google
        .object(body, kind, fields)
        .map_err(|_| INVALID)?;
    // AIP-203 output-only state is server assigned.
    doc.as_object_mut().ok_or(INVALID)?.remove("state");
    if let Some(labels) = doc.get("labels") {
        let labels = labels.as_object().ok_or(INVALID)?;
        if labels.len() > 4090 || labels.values().any(|v| !v.is_string()) {
            return Err(INVALID);
        }
    }
    if let Some(roles) = doc.get("databaseRoles") {
        let roles = roles.as_array().ok_or(INVALID)?;
        if roles.len() > 4094 || roles.iter().any(|v| !v.is_string()) {
            return Err(INVALID);
        }
    }
    Ok(doc)
}
fn stamp(doc: &mut Value, host: &dyn Host, create: bool, kind: &str) -> Result<()> {
    if kind == "users" {
        if create {
            doc["userType"] = json!("ALLOYDB_BUILT_IN");
        }
        return Ok(());
    }
    let now = OffsetDateTime::from_unix_timestamp_nanos(i128::from(host.unix_millis()) * 1_000_000)
        .map_err(|_| INTERNAL)?
        .format(&Rfc3339)
        .map_err(|_| INTERNAL)?;
    if create {
        let mut bytes = [0u8; 16];
        host.random(&mut bytes).map_err(|_| INTERNAL)?;
        bytes[6] = (bytes[6] & 15) | 64;
        bytes[8] = (bytes[8] & 63) | 128;
        let raw = format!("{:032x}", u128::from_be_bytes(bytes));
        doc["uid"] = json!(format!(
            "{}-{}-{}-{}-{}",
            &raw[..8],
            &raw[8..12],
            &raw[12..16],
            &raw[16..20],
            &raw[20..]
        ));
        doc["createTime"] = json!(now);
        doc["state"] = json!("READY");
        doc["reconciling"] = json!(false);
        if kind == "clusters" {
            doc["clusterType"] = json!("PRIMARY");
        }
    }
    doc["updateTime"] = json!(now);
    doc["etag"] = json!(random_hex::<8>(host).map_err(|_| INTERNAL)?);
    Ok(())
}

fn serve(
    tx: &Transaction<'_>,
    host: &dyn Host,
    actor: &str,
    req: &Request<Vec<u8>>,
    permission: &mut String,
) -> Result<Value> {
    let path: Vec<_> = req.uri().path().split('/').collect();
    let [
        "",
        "alloydb",
        "v1",
        "projects",
        project,
        "locations",
        location,
        tail @ ..,
    ] = path.as_slice()
    else {
        return Err(UNSERVED);
    };
    let verb = req.method().as_str();
    let scope = format!("projects/{PROJECT}/locations/{location}");
    let (parent, kind, id) = match tail {
        [kind @ ("clusters" | "operations"), ids @ ..] if ids.len() <= 1 => {
            (scope.clone(), *kind, ids.first().copied())
        }
        [
            "clusters",
            cluster,
            kind @ ("instances" | "users"),
            ids @ ..,
        ] if ids.len() <= 1 && valid_id(cluster) => (
            format!("{scope}/clusters/{cluster}"),
            *kind,
            ids.first().copied(),
        ),
        _ => return Err(UNSERVED),
    };
    let action = match (verb, id) {
        ("GET", None) => "list",
        ("GET", Some(_)) => "get",
        ("POST", None) => "create",
        ("PATCH", Some(_)) => "update",
        ("DELETE", Some(_)) => "delete",
        _ => return Err(UNSERVED),
    };
    if kind == "operations" && verb != "GET" {
        return Err(UNSERVED);
    }
    *permission = format!("alloydb.{kind}.{action}");
    let param = match verb {
        "POST" => collection(kind).ok_or(UNSERVED)?.0,
        "PATCH" => "updateMask",
        _ => "",
    };
    let method = Method {
        permission,
        query: if param.is_empty() { &[] } else { &[param] },
        body_limit: 256 * 1024,
    };
    let config = Project {
        service: "alloydb",
        owner: OWNER,
        project: PROJECT,
        locations: &[
            "global",
            "us-central1",
            "us-east1",
            "us-west1",
            "europe-west1",
            "asia-northeast1",
        ],
    };
    if project.is_empty()
        || config
            .authorize(
                Some(actor),
                if *project == NUMBER { PROJECT } else { project },
                verb,
                Some(&method),
                None,
            )
            .is_err()
    {
        return Err(Error(
            403,
            "PERMISSION_DENIED",
            "The local project owner is required.",
        ));
    }
    config
        .check_id("locations", location, |_, _| false)
        .map_err(|_| INVALID)?;
    let mut query = std::collections::BTreeMap::new();
    for (k, v) in form_urlencoded::parse(req.uri().query().unwrap_or_default().as_bytes()) {
        method
            .parameter(&k, &v, query.contains_key(&k))
            .map_err(|_| INVALID)?;
        query.insert(k, v);
    }
    if !matches!(verb, "POST" | "PATCH") && !req.body().is_empty() {
        return Err(INVALID);
    }
    if parent != scope && find(tx, &parent)?.is_none() {
        return Err(MISSING);
    }
    if action == "list" {
        return list(tx, &parent, kind);
    }
    let arg = query.get(param).map_or("", |s| s.as_ref());
    let id = id.unwrap_or(arg);
    if !valid_id(id) {
        return Err(INVALID);
    }
    let name = format!("{parent}/{kind}/{id}");
    if kind == "operations" {
        return parse(
            tx.query_row(
                "SELECT document FROM gcp_catalog_operations WHERE api='alloydb' AND
             scope=? AND name=?",
                [&scope, &name],
                |r| r.get(0),
            )
            .optional()?
            .ok_or(MISSING)?,
        );
    }
    let (_, limit, ty) = collection(kind).ok_or(UNSERVED)?;
    let previous = find(tx, &name)?;
    let mut doc = match verb {
        "GET" => return previous.ok_or(MISSING),
        "POST" => {
            let mut value = payload(kind, req.body())?;
            if kind == "clusters"
                && ![&value["network"], &value["networkConfig"]["network"]]
                    .iter()
                    .any(|v| v.as_str().is_some_and(|s| !s.is_empty()))
            {
                return Err(INVALID);
            }
            if kind == "instances"
                && !matches!(
                    value["instanceType"].as_str(),
                    Some("PRIMARY" | "READ_POOL" | "SECONDARY")
                )
            {
                return Err(INVALID);
            }
            if previous.is_some() {
                return Err(Error(409, "ALREADY_EXISTS", "The resource already exists."));
            }
            if tx.query_row(
                "SELECT count(*) FROM gcp_catalog_resources WHERE api='alloydb' AND
             parent=? AND collection=?",
                params![parent, kind],
                |r| r.get::<_, i64>(0),
            )? >= limit
            {
                return Err(FULL);
            }
            value["name"] = json!(name);
            value
        }
        "PATCH" => {
            let mut current = previous.ok_or(MISSING)?;
            let mut patch = payload(kind, req.body())?;
            if !mutable(kind, arg)
                || patch
                    .as_object()
                    .is_none_or(|v| v.len() != 1 || !v.contains_key(arg))
            {
                return Err(INVALID);
            }
            current[arg] = patch[arg].take();
            current
        }
        "DELETE" => {
            previous.ok_or(MISSING)?;
            if tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM gcp_catalog_resources WHERE api='alloydb'
             AND parent=?)",
                [&name],
                |r| r.get::<_, bool>(0),
            )? {
                return Err(Error(
                    400,
                    "FAILED_PRECONDITION",
                    "The resource still has child resources.",
                ));
            }
            if tx.execute(
                "DELETE FROM gcp_catalog_resources WHERE api='alloydb' AND name=?",
                [&name],
            )? != 1
            {
                return Err(INTERNAL);
            }
            Value::Null
        }
        _ => return Err(UNSERVED),
    };
    if !doc.is_null() {
        stamp(&mut doc, host, verb == "POST", kind)?;
        let data = doc.to_string();
        if data.len() > 64 * 1024 {
            return Err(INVALID);
        }
        if verb == "POST" {
            tx.execute(
                "INSERT INTO gcp_catalog_resources VALUES('alloydb',?,?,?,?,?,?,1)",
                params![name, parent, kind, id, data, next(tx)?],
            )?;
        } else if tx.execute(
            "UPDATE gcp_catalog_resources SET document=?,generation=generation+1
             WHERE api='alloydb' AND name=? AND generation<9223372036854775807",
            params![data, name],
        )? != 1
        {
            return Err(INTERNAL);
        }
        if tx.query_row(
            "SELECT coalesce(sum(length(document)),0) FROM gcp_catalog_resources",
            [],
            |r| r.get::<_, i64>(0),
        )? > 32 << 20
        {
            return Err(FULL);
        }
    }
    if kind == "users" {
        return Ok(if doc.is_null() { json!({}) } else { doc });
    }
    operation(tx, host, &scope, doc, ty)
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    actor: &str,
    req: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let mut permission = String::new();
    let result = (|| -> Result<Value> {
        let tx = db.transaction()?;
        let value = serve(&tx, host, actor, req, &mut permission)?;
        tx.commit()?;
        Ok(value)
    })();
    let (status, body) = match result {
        Ok(v) => (200, v),
        Err(Error(code, status, text)) => (
            code,
            json!({"error":{"code":code,"status":status,"message":text}}),
        ),
    };
    let mut response = Response::builder()
        .status(status)
        .header("content-type", "application/json; charset=UTF-8");
    if !permission.is_empty() {
        response = response.header("X-Simulator-GCP-Permission", permission)
    }
    response.body(body.to_string().into_bytes()).unwrap()
}
