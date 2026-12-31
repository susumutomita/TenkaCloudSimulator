//! Owner-only key and label metadata. The registry checks the selected owner
//! before opening the database. No configuration values are selected.
use super::Store;
use base64::{
    Engine,
    engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD},
};
use http::{Method, Request, Response, StatusCode};
use rusqlite::{Connection, params};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use tenka_sim_core::Host;
use tenka_sim_rules::azure::SUBSCRIPTION;

type Reply = Response<Vec<u8>>;
const BAD: StatusCode = StatusCode::BAD_REQUEST;
const INTERNAL: StatusCode = StatusCode::INTERNAL_SERVER_ERROR;
const UNSUPPORTED: StatusCode = StatusCode::NOT_IMPLEMENTED;

fn encode(v: &Value) -> String {
    v.to_string()
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029")
}

fn cursor(query: &str) -> Result<Option<String>, StatusCode> {
    let mut version = false;
    let mut after = None;
    for pair in query.split('&') {
        let (key, value) = pair.split_once('=').ok_or(BAD)?;
        if key.eq_ignore_ascii_case("api-version") && !version && value == "2026-04-01" {
            version = true;
        } else if key.eq_ignore_ascii_case("after") && after.is_none() {
            let raw = URL_SAFE_NO_PAD.decode(value).map_err(|_| BAD)?;
            let [name]: [String; 1] = serde_json::from_slice(&raw).map_err(|_| BAD)?;
            after = Some(name);
        } else if ["name", "$select"]
            .iter()
            .any(|k| key.eq_ignore_ascii_case(k))
        {
            return Err(UNSUPPORTED);
        } else {
            return Err(BAD);
        }
    }
    if !version {
        return Err(BAD);
    }
    Ok(after)
}

fn list(
    db: &mut Connection,
    clock: impl FnOnce() -> i64,
    request: &Request<Vec<u8>>,
) -> Result<Reply, StatusCode> {
    let (store, path) = request
        .uri()
        .path()
        .strip_prefix('/')
        .and_then(|p| p.split_once('/'))
        .ok_or(StatusCode::NOT_FOUND)?;
    let (column, kind) = match path {
        "keys" => ("key", "keyset"),
        "labels" => ("label", "labelset"),
        _ => return Err(UNSUPPORTED),
    };
    if !matches!(*request.method(), Method::GET | Method::HEAD) {
        return Err(StatusCode::METHOD_NOT_ALLOWED);
    }
    if !request.body().is_empty()
        || request.headers().contains_key("accept-datetime")
        || request.headers().contains_key("authorization")
    {
        return Err(UNSUPPORTED);
    }
    if store.is_empty()
        || !store
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'-')
    {
        return Err(StatusCode::NOT_FOUND);
    }
    let after = cursor(request.uri().query().unwrap_or_default())?;
    let tx = db.transaction().map_err(|_| INTERNAL)?;
    let suffix = format!("/{}", store.to_ascii_lowercase());
    let (id, doc) = {
        let mut stmt=tx.prepare("SELECT key,document FROM azure_arm_resources WHERE subscription=?1 AND type='microsoft.appconfiguration/configurationstores' AND substr(key,-length(?2))=?2 LIMIT 2").map_err(|_|INTERNAL)?;
        let mut rows = stmt
            .query(params![SUBSCRIPTION, suffix])
            .map_err(|_| INTERNAL)?;
        let row = rows
            .next()
            .map_err(|_| INTERNAL)?
            .ok_or(StatusCode::NOT_FOUND)?;
        let key: String = row.get(0).map_err(|_| INTERNAL)?;
        let doc: String = row.get(1).map_err(|_| INTERNAL)?;
        if rows.next().map_err(|_| INTERNAL)?.is_some() {
            return Err(StatusCode::NOT_FOUND);
        }
        (
            key,
            serde_json::from_str::<Value>(&doc).map_err(|_| INTERNAL)?,
        )
    };
    if let Some(access) = doc.pointer("/properties/publicNetworkAccess")
        && !access
            .as_str()
            .is_some_and(|v| v.is_empty() || v.eq_ignore_ascii_case("Enabled"))
    {
        return Err(StatusCode::FORBIDDEN);
    }
    let free = doc
        .pointer("/sku/name")
        .and_then(Value::as_str)
        .is_some_and(|tier| {
            tier.eq_ignore_ascii_case("free") || tier.eq_ignore_ascii_case("developer")
        });
    Store {
        tx: &tx,
        id: &id,
        now_ms: clock(),
        free,
    }
    .expire()
    .map_err(|_| INTERNAL)?;
    let mut names = {
        let sql = format!(
            "SELECT DISTINCT {column} FROM azure_appconfig_revisions WHERE store=?1 AND until IS NULL AND (?2 IS NULL OR {column}>?2) ORDER BY 1 LIMIT 101"
        );
        let mut stmt = tx.prepare(&sql).map_err(|_| INTERNAL)?;
        stmt.query_map(params![id, after], |r| r.get::<_, String>(0))
            .map_err(|_| INTERNAL)?
            .collect::<Result<Vec<_>, _>>()
            .map_err(|_| INTERNAL)?
    };
    let seq: i64 = tx
        .query_row(
            "SELECT coalesce(max(seq),0) FROM azure_appconfig_revisions WHERE store=?",
            [id],
            |r| r.get(0),
        )
        .map_err(|_| INTERNAL)?;
    tx.commit().map_err(|_| INTERNAL)?;
    let mut body = json!({});
    if names.len() > 100 {
        names.pop();
        let token = URL_SAFE_NO_PAD.encode(encode(&json!([names.last()])));
        body["@nextLink"] = json!(format!(
            "/_simulator/providers/azure-appconfig/{store}/{path}?after={token}&api-version=2026-04-01"
        ));
    }
    body["items"] = Value::Array(
        names
            .iter()
            .map(|v| json!({"name":(!v.is_empty()).then_some(v)}))
            .collect(),
    );
    let mut data = encode(&body);
    let etag = URL_SAFE_NO_PAD.encode(Sha256::digest(data.as_bytes()));
    let mut builder = Response::builder()
        .header("etag", format!("\"{etag}\""))
        .header(
            "sync-token",
            format!("local={};sn={seq}", STANDARD.encode(seq.to_string())),
        );
    if let Some(link) = body["@nextLink"].as_str() {
        builder = builder.header("link", format!("<{link}>; rel=\"next\""));
    }
    for header in ["if-match", "if-none-match"] {
        let mut given = false;
        let mut hit = false;
        for value in request.headers().get_all(header) {
            for part in value.to_str().map_err(|_| BAD)?.split(',') {
                let tag = part.trim().trim_matches('"');
                given |= !tag.is_empty();
                hit |= tag == "*" || tag == etag;
            }
        }
        if header == "if-match" && given && !hit {
            return Err(StatusCode::PRECONDITION_FAILED);
        }
        if header == "if-none-match" && hit {
            return builder.status(304).body(Vec::new()).map_err(|_| INTERNAL);
        }
    }
    data.push('\n');
    builder
        .header(
            "content-type",
            format!("application/vnd.microsoft.appconfig.{kind}+json; charset=utf-8"),
        )
        .body(if request.method() == Method::HEAD {
            Vec::new()
        } else {
            data.into_bytes()
        })
        .map_err(|_| INTERNAL)
}

pub fn handle(db: &mut Connection, host: &dyn Host, request: &Request<Vec<u8>>) -> Reply {
    let reply = list(db, || host.unix_millis(), request).unwrap_or_else(|status| {
        let mut result = Response::new(Vec::new());
        *result.status_mut() = status;
        result
    });
    with_request_id(host, reply)
}

pub fn owner_refused(host: &dyn Host) -> Reply {
    // The response must not depend on the requested store or its existence.
    let mut reply = Response::new(
        br#"{"type":"about:blank","title":"Forbidden","detail":"Only the configured local Azure owner may use this store.","status":403}
"#.to_vec(),
    );
    *reply.status_mut() = StatusCode::FORBIDDEN;
    reply.headers_mut().insert(
        http::header::CONTENT_TYPE,
        http::HeaderValue::from_static("application/problem+json; charset=utf-8"),
    );
    with_request_id(host, reply)
}

fn with_request_id(host: &dyn Host, mut reply: Reply) -> Reply {
    let mut id = [0u8; 16];
    if host.random(&mut id).is_ok()
        && let Ok(value) = URL_SAFE_NO_PAD.encode(id).parse()
    {
        reply.headers_mut().insert("x-ms-request-id", value);
    }
    reply
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn next_links_keep_the_public_store_and_collection() {
        let mut db = Connection::open_in_memory().unwrap();
        db.execute_batch(
            "CREATE TABLE azure_arm_resources(subscription,type,key,document);
             CREATE TABLE azure_appconfig_revisions(store,seq,key,label,until);
             CREATE TABLE azure_appconfig_snapshots(store,expires);",
        )
        .unwrap();
        db.execute(
            "INSERT INTO azure_arm_resources VALUES(?,'microsoft.appconfiguration/configurationstores','/stores/sample','{}')",
            [SUBSCRIPTION],
        ).unwrap();
        for i in 0..101 {
            db.execute(
                "INSERT INTO azure_appconfig_revisions VALUES('/stores/sample',?,?,?,NULL)",
                params![i, format!("key-{i:03}"), format!("label-{i:03}")],
            )
            .unwrap();
        }
        let mut get = |path: &str| {
            let req = Request::get(path).body(Vec::new()).unwrap();
            let reply = list(&mut db, || 0, &req).unwrap();
            let data: Value = serde_json::from_slice(reply.body()).unwrap();
            (data, reply.headers().get("link").cloned())
        };
        for (collection, last) in [("keys", "key-100"), ("labels", "label-100")] {
            let path = format!("/Sample/{collection}");
            let (first, header) = get(&format!("{path}?api-version=2026-04-01"));
            assert_eq!(first["items"].as_array().unwrap().len(), 100);
            let link = first["@nextLink"].as_str().unwrap();
            assert_eq!(
                header.unwrap().to_str().unwrap(),
                format!("<{link}>; rel=\"next\"")
            );
            let routed = link
                .strip_prefix("/_simulator/providers/azure-appconfig")
                .unwrap();
            assert_eq!(routed.split_once('?').unwrap().0, path);
            let (second, header) = get(routed);
            assert_eq!(second, json!({"items":[{"name":last}]}));
            assert!(header.is_none());
        }
    }
}
