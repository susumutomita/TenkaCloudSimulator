//! Resource groups of the locally bound ARM subscription.
use crate::OWNER;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use http::{Request, Response};
use regex::Regex;
use rusqlite::{Connection, OptionalExtension, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::sync::LazyLock;
use tenka_sim_core::Host;
use tenka_sim_rules::azure::{self, ENV, SUBSCRIPTION};
mod write;

const VERSION: &str = "2025-04-01";
const KIND: &str = "microsoft.resources/resourcegroups";
const PREFIX: &str = "/_simulator/providers/azure-arm";
const GET: &str = "Microsoft.Resources/ResourceGroups_Get";
const HEAD: &str = "Microsoft.Resources/ResourceGroups_CheckExistence";
const LIST: &str = "Microsoft.Resources/ResourceGroups_List";
const PUT: &str = "Microsoft.Resources/ResourceGroups_CreateOrUpdate";
const PATCH: &str = "Microsoft.Resources/ResourceGroups_Update";
const DELETE: &str = "Microsoft.Resources/ResourceGroups_Delete";
type Input = Request<Vec<u8>>;
type Reply = Response<Vec<u8>>;
type Result<T> = std::result::Result<T, Failure>;

pub fn describe(catalog: &mut Value) {
    let provider = json!({"namespace":"Microsoft.Resources","apiVersion":VERSION,
        "title":"Resource groups","operations":6,"types":[{"type":"Microsoft.Resources/resourceGroups","title":"Resource groups"}]});
    crate::append_provider(catalog, provider, &[PUT, DELETE, GET, HEAD, LIST, PATCH]);
}

#[derive(Debug)]
struct Failure(u16, &'static str, String);
impl From<rusqlite::Error> for Failure {
    fn from(_: rusqlite::Error) -> Self {
        internal()
    }
}
fn internal() -> Failure {
    Failure(
        500,
        "InternalServerError",
        "Simulator ARM state operation failed.".into(),
    )
}
fn unsupported() -> Failure {
    Failure(
        501,
        "NotImplemented",
        "The simulator serves only the operations on resource groups at this path.".into(),
    )
}
fn invalid() -> Failure {
    Failure(
        400,
        "InvalidQueryParameterValue",
        "Invalid resource group query.".into(),
    )
}
fn absent(name: &str) -> Failure {
    Failure(
        404,
        "ResourceGroupNotFound",
        format!("Resource group '{name}' could not be found."),
    )
}
fn json_reply(status: u16, value: Value) -> Reply {
    Response::builder()
        .status(status)
        .header("content-type", "application/json; charset=utf-8")
        .body(value.to_string().into_bytes())
        .unwrap()
}

#[derive(Serialize, Deserialize)]
struct Cursor {
    s: String,
    t: String,
    a: i64,
}

fn position(token: &str, scope: &str) -> Result<i64> {
    if token.is_empty() {
        return Ok(0);
    }
    URL_SAFE_NO_PAD
        .decode(token)
        .ok()
        .and_then(|raw| serde_json::from_slice::<Cursor>(&raw).ok())
        .filter(|c| c.s == scope && c.t == KIND)
        .map(|c| c.a)
        .ok_or_else(|| {
            Failure(
                400,
                "InvalidSkipToken",
                "The $skiptoken is invalid for this list operation.".into(),
            )
        })
}

fn list(
    db: &Connection,
    r: &Input,
    parent: &str,
    top: Option<(&str, &str)>,
    token: &str,
) -> Result<Reply> {
    let limit = match top {
        None => 100,
        Some((_, text)) => text
            .parse::<i64>()
            .ok()
            .filter(|n| *n > 0)
            .ok_or_else(invalid)?
            .min(1000),
    };
    let scope = format!("parent:{parent}");
    let after = position(token, &scope)?;
    let mut stmt = db.prepare(
        "SELECT document,seq FROM azure_arm_resources
        WHERE subscription=? AND parent=? AND type=? AND seq>? ORDER BY seq LIMIT ?",
    )?;
    let mut rows = stmt.query(params![SUBSCRIPTION, parent, KIND, after, limit + 1])?;
    let mut items = Vec::new();
    let mut last = after;
    let mut result = json!({});
    while let Some(row) = rows.next()? {
        if items.len() == limit as usize {
            let authority = r
                .headers()
                .get("host")
                .and_then(|v| v.to_str().ok())
                .and_then(|s| s.parse::<http::uri::Authority>().ok())
                .filter(|v| {
                    !v.as_str().contains('@')
                        && matches!(v.host(), "127.0.0.1" | "localhost" | "[::1]")
                })
                .ok_or_else(invalid)?;
            let cursor = Cursor {
                s: scope,
                t: KIND.into(),
                a: last,
            };
            let encoded =
                URL_SAFE_NO_PAD.encode(serde_json::to_vec(&cursor).map_err(|_| internal())?);
            let mut query = form_urlencoded::Serializer::new(String::new());
            query.append_pair("$skiptoken", &encoded);
            if let Some((key, value)) = top {
                query.append_pair(key, value);
            }
            query.append_pair("api-version", VERSION);
            result["nextLink"] = json!(format!(
                "{}://{authority}{PREFIX}/{}?{}",
                tenka_sim_wire::scheme(r),
                r.uri().path().trim_matches('/'),
                query.finish()
            ));
            break;
        }
        items.push(document(row.get(0)?)?);
        last = row.get(1)?;
    }
    result["value"] = Value::Array(items);
    Ok(json_reply(200, result))
}

fn document(raw: String) -> Result<Value> {
    let doc: Value = serde_json::from_str(&raw).map_err(|_| internal())?;
    if !doc["type"]
        .as_str()
        .is_some_and(|s| s.eq_ignore_ascii_case(KIND))
    {
        return Err(internal());
    }
    Ok(doc)
}

fn serve(
    db: Option<&mut Connection>,
    host: &dyn Host,
    actor: &str,
    r: &Input,
    operation: &mut Option<&'static str>,
) -> Result<Reply> {
    let path = r.uri().path().trim_matches('/');
    let parts: Vec<_> = path.split('/').take(5).collect();
    if !(3..=4).contains(&parts.len())
        || !parts[0].eq_ignore_ascii_case("subscriptions")
        || !parts[2].eq_ignore_ascii_case("resourcegroups")
    {
        return Err(unsupported());
    }
    let op = match (r.method().as_str(), parts.len()) {
        ("GET", 3) => LIST,
        ("GET", 4) => GET,
        ("HEAD", 4) => HEAD,
        ("PUT", 4) => PUT,
        ("PATCH", 4) => PATCH,
        ("DELETE", 4) => DELETE,
        _ => return Err(unsupported()),
    };
    *operation = Some(op);
    let raw = r.uri().query().unwrap_or_default();
    let fields: Vec<_> = form_urlencoded::parse(raw.as_bytes()).collect();
    let mut versions = fields
        .iter()
        .filter(|(k, _)| k == "api-version")
        .map(|(_, v)| v.as_ref());
    match versions.next() {
        None | Some("") => {
            return Err(Failure(
                400,
                "MissingApiVersionParameter",
                "The api-version query parameter (?api-version=) is required for all requests."
                    .into(),
            ));
        }
        Some(VERSION) if versions.next().is_none() => (),
        _ => {
            return Err(Failure(
                400,
                "InvalidApiVersionParameter",
                format!("The supported version for Microsoft.Resources is '{VERSION}'."),
            ));
        }
    }
    let db = db.filter(|_| actor == OWNER && parts[1] == SUBSCRIPTION).ok_or_else(|| {
        let message = format!(
            "The client '{actor}' does not have authorization to perform action \
             'Microsoft.Resources/subscriptions/resourceGroups/{}' over scope '/{path}' or the scope is invalid.",
            match op {
                DELETE => "delete",
                PUT | PATCH => "write",
                _ => "read",
            }
        );
        Failure(403, "AuthorizationFailed", message)
    })?;
    let mut top = None;
    let mut token = None;
    for (key, value) in &fields {
        match key.to_ascii_lowercase().as_str() {
            "api-version" if key == "api-version" => (),
            "$top" if op == LIST && top.is_none() => top = Some((key.as_ref(), value.as_ref())),
            "$skiptoken" if op == LIST && token.is_none() => token = Some(value.as_ref()),
            _ => return Err(invalid()),
        }
    }
    if r.body().len() > 256 << 10 {
        return Err(Failure(
            413,
            "RequestEntityTooLarge",
            "Requests of this operation are limited to 256 KiB by the simulator.".into(),
        ));
    }
    if !matches!(op, PUT | PATCH) && !r.body().trim_ascii().is_empty() {
        return Err(Failure(
            400,
            "InvalidRequestContent",
            "This operation does not accept a request body.".into(),
        ));
    }
    let tx = db.transaction()?;
    let (subscription, tenant, owner): (String, String, String) = tx.query_row(
        "SELECT subscription,tenant,owner FROM azure_arm_scopes WHERE environment=?",
        [ENV],
        |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
    )?;
    azure::arm(&subscription, &tenant, &owner, &OWNER).map_err(|_| internal())?;
    let parent = format!("/subscriptions/{SUBSCRIPTION}");
    if op == LIST {
        return list(&tx, r, &parent, top, token.unwrap_or_default());
    }
    static NAME: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^[-\p{L}\p{Mn}\p{Nd}\p{Pc}._()]{0,89}[-\p{L}\p{Mn}\p{Nd}\p{Pc}()]$").unwrap()
    });
    let name = percent_encoding::percent_decode_str(parts[3])
        .decode_utf8()
        .map_err(|_| invalid())?;
    if !NAME.is_match(&name) {
        return Err(Failure(
            400,
            "InvalidResourceName",
            format!(
                "Resource name '{name}' is invalid. It must match {}.",
                NAME.as_str()
            ),
        ));
    }
    // Go stores keys with strings.ToLower (one rune at a time, without contextual sigma).
    let key = format!(
        "{parent}/resourcegroups/{}",
        tenka_sim_rules::policy::lower(&name)
    );
    let raw: Option<String> = tx
        .query_row(
            "SELECT document FROM azure_arm_resources
         WHERE subscription=? AND parent=? AND type=? AND key=?",
            params![SUBSCRIPTION, parent, KIND, key],
            |row| row.get(0),
        )
        .optional()?;
    if op == HEAD {
        return Ok(Response::builder()
            .status(if raw.is_some() { 204 } else { 404 })
            .body(vec![])
            .unwrap());
    }
    let stored = raw.map(document).transpose()?;
    if op == GET {
        return Ok(json_reply(200, stored.ok_or_else(|| absent(&name))?));
    }
    let group = write::Group {
        name: &name,
        key: &key,
        parent: &parent,
        stored,
    };
    let reply = if op == DELETE {
        group.delete(&tx)?;
        Response::builder().status(200).body(vec![]).unwrap()
    } else {
        let (status, doc) = group.put(&tx, host, r.body(), op == PATCH)?;
        json_reply(status, doc)
    };
    tx.commit()?;
    Ok(reply)
}

pub fn handle(db: Option<&mut Connection>, host: &dyn Host, actor: &str, r: &Input) -> Reply {
    let mut op = None;
    let mut out =
        serve(db, host, actor, r, &mut op).unwrap_or_else(|Failure(status, code, message)| {
            json_reply(status, json!({"error":{"code":code,"message":message}}))
        });
    if let Some(id) = op {
        out.headers_mut().insert(
            "x-simulator-azure-operation",
            http::HeaderValue::from_static(id),
        );
    }
    let mut id = [0u8; 16];
    if host.random(&mut id).is_ok() {
        id[6] = (id[6] & 15) | 64;
        id[8] = (id[8] & 63) | 128;
        let n = u128::from_be_bytes(id);
        let text = format!(
            "{:08x}-{:04x}-{:04x}-{:04x}-{:012x}",
            n >> 96,
            (n >> 80) as u16,
            (n >> 64) as u16,
            (n >> 48) as u16,
            n & 0xffffffffffff
        );
        out.headers_mut()
            .insert("x-ms-request-id", text.parse().unwrap());
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::Duration;
    use tenka_sim_core::Task;

    struct Clock;
    impl Host for Clock {
        fn unix_millis(&self) -> i64 {
            1_800_000_000_000
        }
        fn elapsed(&self) -> Duration {
            Duration::ZERO
        }
        fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
            bytes.fill(1);
            Ok(())
        }
        fn sleep(&self, _: Duration) -> Task {
            Box::pin(std::future::pending())
        }
        fn spawn(&self, _: Task) {
            unreachable!()
        }
        fn log(&self, _: &str) {}
    }

    #[test]
    fn a_group_is_created_tagged_listed_and_deleted_under_go_keys() {
        let mut db = Connection::open_in_memory().unwrap();
        db.execute_batch(include_str!(concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../../generated/schema/default.sql"
        )))
        .unwrap();
        let tx = db.transaction().unwrap();
        crate::schema::bind(&tx, &Clock).unwrap();
        tx.commit().unwrap();
        let parent = format!("/subscriptions/{SUBSCRIPTION}");
        let mut call = |actor: &str, method: &str, name: &str, body: Value| {
            let name =
                percent_encoding::utf8_percent_encode(name, percent_encoding::NON_ALPHANUMERIC);
            let request = Request::builder()
                .method(method)
                .uri(format!(
                    "{parent}/resourceGroups/{name}?api-version={VERSION}"
                ))
                .body(if body.is_null() {
                    vec![]
                } else {
                    body.to_string().into_bytes()
                })
                .unwrap();
            let reply = handle(Some(&mut db), &Clock, actor, &request);
            let body = serde_json::from_slice(reply.body()).unwrap_or(Value::Null);
            (reply.status().as_u16(), body)
        };
        // Go lowers one rune at a time, so the final sigma keeps its form.
        for (name, other) in [("İstanbul", "istanbul"), ("ΟΣ", "οσ")] {
            let group = json!({"location":"Japan East","tags":{"team":"a"}});
            assert_eq!(call("another", "PUT", name, group.clone()).0, 403);
            let (status, doc) = call(OWNER.get(), "PUT", name, group.clone());
            assert_eq!((status, &doc["location"]), (201, &json!("japaneast")));
            assert_eq!(call(OWNER.get(), "PUT", other, group).0, 200);
            assert_eq!(
                call(OWNER.get(), "PUT", name, json!({"location":"eastus"})).0,
                409
            );
            let tagged = call(OWNER.get(), "PATCH", name, json!({"tags":{"team":"b"}}));
            assert_eq!((tagged.0, &tagged.1["tags"]["team"]), (200, &json!("b")));
            let read = call(OWNER.get(), "GET", other, Value::Null);
            assert_eq!((read.0, &read.1["name"]), (200, &json!(name)));
            assert_eq!(call(OWNER.get(), "HEAD", name, Value::Null).0, 204);
            assert_eq!(call(OWNER.get(), "DELETE", name, Value::Null).0, 200);
            for (method, status) in [("GET", 404), ("HEAD", 404), ("DELETE", 404)] {
                assert_eq!(call(OWNER.get(), method, name, Value::Null).0, status);
            }
        }
    }

    #[test]
    fn a_deleted_group_takes_its_history_with_it() {
        let mut db = Connection::open_in_memory().unwrap();
        db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
            .unwrap();
        let tx = db.transaction().unwrap();
        let parent = format!("/subscriptions/{SUBSCRIPTION}");
        let group = |name| format!("{parent}/resourcegroups/{name}");
        let (key, other) = (group("web"), group("web_2"));
        for key in [&key, &other] {
            tx.execute(
                "INSERT INTO azure_arm_resources VALUES(?1,?1,?2,?3,?4,'{}',length(?1),1)",
                params![key, SUBSCRIPTION, parent, KIND],
            )
            .unwrap();
            // Go records the deployments of a group and of what it holds.
            for (kind, scope) in [("a", key.clone()), ("b", format!("{key}/providers/x"))] {
                tx.execute(
                    "INSERT INTO azure_arm_records VALUES(?1,?2,?2,'{}',1,'h')",
                    params![kind, scope],
                )
                .unwrap();
            }
        }
        let web = write::Group {
            name: "web",
            key: &key,
            parent: &parent,
            stored: Some(json!({})),
        };
        web.delete(&tx).unwrap();
        let left: Vec<String> = tx
            .prepare("SELECT scope FROM azure_arm_records ORDER BY kind")
            .unwrap()
            .query_map([], |row| row.get(0))
            .unwrap()
            .collect::<rusqlite::Result<_>>()
            .unwrap();
        assert_eq!(left, [other.clone(), format!("{other}/providers/x")]);
    }

    #[test]
    fn pages_follow_stored_sequence_and_preserve_names() {
        let db = Connection::open_in_memory().unwrap();
        db.execute(
            "CREATE TABLE azure_arm_resources(subscription, parent, type, seq, document)",
            [],
        )
        .unwrap();
        let parent = format!("/subscriptions/{SUBSCRIPTION}");
        for (seq, name) in [(5, "Workshop"), (2, "Zoo")] {
            db.execute(
                "INSERT INTO azure_arm_resources VALUES(?,?,?,?,?)",
                params![
                    SUBSCRIPTION,
                    parent,
                    KIND,
                    seq,
                    json!({"type":"Microsoft.Resources/resourceGroups","name":name}).to_string()
                ],
            )
            .unwrap();
        }
        let page = |token: &str| {
            let req = Request::get(format!("{parent}/resourceGroups"))
                .header("host", "127.0.0.1")
                .body(vec![])
                .unwrap();
            let out = list(&db, &req, &parent, Some(("$top", "1")), token).unwrap();
            serde_json::from_slice::<Value>(out.body()).unwrap()
        };
        let first = page("");
        assert_eq!(first["value"][0]["name"], "Zoo");
        let link: http::Uri = first["nextLink"].as_str().unwrap().parse().unwrap();
        let second = page(
            &form_urlencoded::parse(link.query().unwrap().as_bytes())
                .find(|(k, _)| k == "$skiptoken")
                .unwrap()
                .1,
        );
        assert_eq!(second["value"][0]["name"], "Workshop");
        assert!(second.get("nextLink").is_none());
    }
}
