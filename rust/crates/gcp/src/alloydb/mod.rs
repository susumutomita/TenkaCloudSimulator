//! Bounded AlloyDB metadata adapter. Resource and completed operation commit together.
use crate::page::Page;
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
/// The history of all services of the catalog together.
const MOST_OPERATIONS: i64 = 10000;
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
fn list(
    tx: &Transaction<'_>,
    parent: &str,
    kind: &str,
    size: Option<&str>,
    token: Option<&str>,
) -> Result<Value> {
    let mut page = Page::new(parent, kind, size, token)
        .map_err(|text| Error(400, "INVALID_ARGUMENT", text))?;
    let sql = if kind == "operations" {
        // Every operation, unless the request asks for a page.
        if size.is_none() && token.is_none() {
            page.size = MOST_OPERATIONS;
        }
        "SELECT seq,document FROM gcp_catalog_operations WHERE api='alloydb' AND
             scope=? AND 'operations'=? AND seq>? ORDER BY seq LIMIT ?"
    } else {
        "SELECT seq,document FROM gcp_catalog_resources WHERE api='alloydb' AND
             parent=? AND collection=? AND seq>? ORDER BY seq LIMIT ?"
    };
    let mut stmt = tx.prepare(sql)?;
    let rows = stmt.query_map(params![parent, kind, page.after, page.size + 1], |r| {
        Ok((r.get(0)?, r.get(1)?))
    })?;
    let (items, next) = page.take(rows.map(|row| -> Result<_> {
        let (seq, text) = row?;
        Ok((seq, parse(text)?))
    }))?;
    let mut out = json!({(kind):items});
    if let Some(token) = next {
        out["nextPageToken"] = json!(token);
    }
    Ok(out)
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
    })? >= MOST_OPERATIONS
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
    let create;
    let parameters: &[&str] = match action {
        "create" => {
            create = [collection(kind).ok_or(UNSERVED)?.0];
            &create
        }
        "update" => &["updateMask"],
        "list" => &["pageSize", "pageToken"],
        "delete" if kind == "clusters" => &["force"],
        _ => &[],
    };
    let method = Method {
        permission,
        query: parameters,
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
        let option = |name: &str| query.get(name).map(|s| s.as_ref());
        return list(tx, &parent, kind, option("pageSize"), option("pageToken"));
    }
    let arg = parameters
        .first()
        .and_then(|name| query.get(*name))
        .map_or("", |s| s.as_ref());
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
            let force = match query.get("force").map(|s| s.as_ref()) {
                None | Some("false") => false,
                Some("true") => true,
                _ => return Err(INVALID),
            };
            previous.ok_or(MISSING)?;
            // Only clusters have children, and those have none.
            if force {
                tx.execute(
                    "DELETE FROM gcp_catalog_resources WHERE api='alloydb' AND parent=?",
                    [&name],
                )?;
            } else if tx.query_row(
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

#[cfg(test)]
mod tests {
    use super::*;
    use std::{cell::Cell, time::Duration};
    use tenka_sim_core::Task;

    #[derive(Default)]
    struct Clock(Cell<u64>);
    impl Host for Clock {
        fn unix_millis(&self) -> i64 {
            1_800_000_000_000
        }
        fn elapsed(&self) -> Duration {
            Duration::ZERO
        }
        fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
            self.0.set(self.0.get() + 1);
            bytes[..8].copy_from_slice(&self.0.get().to_le_bytes());
            Ok(())
        }
        fn sleep(&self, _: Duration) -> Task {
            unreachable!()
        }
        fn spawn(&self, _: Task) {
            unreachable!()
        }
        fn log(&self, _: &str) {}
    }

    struct Team(Connection, Clock);

    impl Team {
        fn new() -> Self {
            let db = Connection::open_in_memory().unwrap();
            db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
                .unwrap();
            db.execute("INSERT INTO gcp_catalog_sequence VALUES(1,1)", [])
                .unwrap();
            Self(db, Clock::default())
        }

        #[track_caller]
        fn call(&mut self, method: &str, path: &str, body: &str, want: u16) -> Value {
            let location = "/alloydb/v1/projects/tenkacloud-local/locations/us-central1";
            let request = Request::builder()
                .method(method)
                .uri(format!("{location}/{path}"))
                .body(body.as_bytes().to_vec())
                .unwrap();
            let reply = handle(&mut self.0, &self.1, OWNER, &request);
            let body: Value = serde_json::from_slice(reply.body()).unwrap();
            assert_eq!(reply.status(), want, "{method} {path}: {body}");
            body
        }

        #[track_caller]
        fn names(&mut self, path: &str, field: &str) -> (Vec<String>, String) {
            let page = self.call("GET", path, "", 200);
            let items = page[field].as_array().unwrap();
            let last = |v: &Value| {
                v["name"]
                    .as_str()
                    .unwrap()
                    .rsplit('/')
                    .next()
                    .unwrap()
                    .into()
            };
            let token = page["nextPageToken"].as_str().unwrap_or_default();
            (items.iter().map(last).collect(), token.into())
        }
    }

    const CLUSTER: &str = r#"{"network":"n"}"#;

    #[test]
    fn lists_have_pages_and_the_history_is_whole() {
        let mut team = Team::new();
        team.call("POST", "clusters?clusterId=main", CLUSTER, 200);
        for id in ["a", "b", "c"] {
            let path = format!("clusters/main/users?userId={id}");
            team.call("POST", &path, "{}", 200);
        }
        let users = "clusters/main/users";
        let (first, token) = team.names(&format!("{users}?pageSize=2"), "users");
        assert_eq!(first, ["a", "b"]);
        let (rest, end) = team.names(&format!("{users}?pageToken={token}"), "users");
        assert_eq!(
            (rest.as_slice(), end.as_str()),
            (&["c".to_string()][..], "")
        );
        for wrong in [
            format!("{users}?pageSize=-1"),
            format!("{users}?pageSize=x"),
            format!("{users}?pageToken=garbage"),
            format!("clusters?pageToken={token}"),
            format!("{users}?filter=a"),
        ] {
            team.call("GET", &wrong, "", 400);
        }

        for _ in 0..120 {
            let path = "clusters/main?updateMask=displayName";
            team.call("PATCH", path, r#"{"displayName":"Main"}"#, 200);
        }
        let (all, token) = team.names("operations", "operations");
        assert_eq!((all.len(), token.as_str()), (121, ""));
        let (first, token) = team.names("operations?pageSize=100", "operations");
        let (rest, _) = team.names(&format!("operations?pageToken={token}"), "operations");
        assert_eq!([first, rest].concat(), all);
    }

    #[test]
    fn a_cluster_with_children_is_deleted_only_by_force() {
        let mut team = Team::new();
        team.call("POST", "clusters?clusterId=main", CLUSTER, 200);
        team.call("POST", "clusters?clusterId=main2", CLUSTER, 200);
        for cluster in ["main", "main2"] {
            let path = format!("clusters/{cluster}/instances?instanceId=p");
            team.call("POST", &path, r#"{"instanceType":"PRIMARY"}"#, 200);
            team.call(
                "POST",
                &format!("clusters/{cluster}/users?userId=app"),
                "{}",
                200,
            );
        }
        for force in ["", "?force=false"] {
            let refused = team.call("DELETE", &format!("clusters/main{force}"), "", 400);
            assert_eq!(refused["error"]["status"], "FAILED_PRECONDITION");
        }
        team.call("DELETE", "clusters/main?force=maybe", "", 400);
        team.call("DELETE", "clusters/main/users/app?force=true", "", 400);
        team.call("GET", "clusters/main/users/app", "", 200);
        let gone = team.call("DELETE", "clusters/main?force=true", "", 200);
        assert_eq!(
            gone["response"]["@type"],
            "type.googleapis.com/google.protobuf.Empty"
        );
        team.call("GET", "clusters/main/users/app", "", 404);
        team.call("POST", "clusters?clusterId=main", CLUSTER, 200);
        assert!(
            team.names("clusters/main/instances", "instances")
                .0
                .is_empty()
        );
        team.call("GET", "clusters/main2/users/app", "", 200);
    }
}
