//! Resource group metadata for the configured local ARM subscription.
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::azure::{ENV, OWNER, SUBSCRIPTION, TENANT, dataplane::authorize, groups::*};
use tenka_sim_wire::google_azure_json::{Protocol, Shape};

const KIND: &str = "microsoft.resources/resourcegroups";
const VERSION: &str = "2025-04-01";
#[derive(Clone, Copy)]
struct Error(u16, &'static str);
const INVALID: Error = Error(400, "InvalidRequestContent");
const QUERY: Error = Error(400, "InvalidQueryParameterValue");
const INTERNAL: Error = Error(500, "InternalServerError");
const UNSERVED: Error = Error(501, "NotImplemented");
const FULL: Error = Error(429, "QuotaExceeded");
const DENIED: Error = Error(403, "AuthorizationFailed");
const MISSING: Error = Error(404, "ResourceGroupNotFound");
type Result<T> = std::result::Result<T, Error>;
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        INTERNAL
    }
}
fn parse(text: String) -> Result<Value> {
    serde_json::from_str(&text).map_err(|_| INTERNAL)
}
fn list(
    tx: &Transaction<'_>,
    req: &Request<Vec<u8>>,
    parent: &str,
    size: i64,
    token: Option<&str>,
) -> Result<Value> {
    let scope = format!("parent:{parent}");
    let after = if let Some(value) = token {
        let cursor: Value =
            serde_json::from_slice(&URL_SAFE_NO_PAD.decode(value).map_err(|_| QUERY)?)
                .map_err(|_| QUERY)?;
        if cursor["s"] != scope || cursor["t"] != KIND {
            return Err(QUERY);
        }
        cursor["a"].as_i64().filter(|a| *a > 0).ok_or(QUERY)?
    } else {
        0
    };
    let mut stmt = tx.prepare(
        "SELECT document,seq FROM azure_arm_resources WHERE parent=? AND type=?
             AND subscription=? AND seq>? ORDER BY seq LIMIT ?",
    )?;
    let mut rows = stmt.query(params![parent, KIND, SUBSCRIPTION, after, size + 1])?;
    let mut items = vec![];
    let mut seq = 0i64;
    let mut out = json!({});
    while let Some(row) = rows.next()? {
        if items.len() as i64 == size {
            // Never send a continuation to an arbitrary authority supplied by the request.
            let address = req
                .headers()
                .get("host")
                .and_then(|v| v.to_str().ok())
                .and_then(|s| s.parse::<std::net::SocketAddr>().ok())
                .filter(|a| a.ip().is_loopback())
                .ok_or(UNSERVED)?;
            let next = URL_SAFE_NO_PAD.encode(json!({"s":scope,"t":KIND,"a":seq}).to_string());
            out["nextLink"] = json!(format!(
                "http://{address}/_simulator/providers/azure-arm{parent}/resourcegroups?api-version={VERSION}&%24top={size}&%24skiptoken={next}"
            ));
            break;
        }
        items.push(parse(row.get(0)?)?);
        seq = row.get(1)?;
    }
    out["value"] = json!(items);
    Ok(out)
}
fn payload(body: &[u8], patch: bool) -> Result<Value> {
    if body.len() > 256 * 1024 {
        return Err(INVALID);
    }
    let fields = [
        ("tags", Shape::Map(&Shape::Text)),
        ("location", Shape::Text),
        ("id", Shape::Text),
        (
            "properties",
            Shape::Object(&[("provisioningState", Shape::Text)]),
        ),
    ];
    let doc = Protocol::Azure
        .object(
            body,
            "ResourceGroup",
            if patch { &fields[..1] } else { &fields },
        )
        .map_err(|_| INVALID)?;
    if let Some(tags) = doc.get("tags") {
        let tags = tags.as_object().ok_or(INVALID)?;
        if tags.len() > 50 {
            return Err(Error(400, "InvalidTagCount"));
        }
        for (name, value) in tags {
            if name.is_empty()
                || name.len() > 512
                || name.contains(['<', '>', '%', '&', '\\', '?', '/'])
                || value.as_str().ok_or(INVALID)?.len() > 256
            {
                return Err(Error(400, "InvalidTagNameCharacters"));
            }
        }
    }
    Ok(doc)
}
fn serve(
    tx: &Transaction<'_>,
    host: &dyn Host,
    actor: &str,
    req: &Request<Vec<u8>>,
    operation: &mut &'static str,
) -> Result<(u16, Value)> {
    let path: Vec<_> = req.uri().path().split('/').collect();
    let ["", prefix, subscription, groups, tail @ ..] = path.as_slice() else {
        return Err(UNSERVED);
    };
    if !prefix.eq_ignore_ascii_case("subscriptions")
        || !groups.eq_ignore_ascii_case("resourcegroups")
    {
        return Err(UNSERVED);
    }
    if authorize(OWNER, Some(actor)).is_err()
        || *subscription != SUBSCRIPTION
        || !tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM azure_arm_scopes WHERE environment=? AND
             subscription=? AND tenant=? AND owner=?)",
            [ENV, SUBSCRIPTION, TENANT, OWNER],
            |r| r.get::<_, bool>(0),
        )?
    {
        return Err(DENIED);
    }
    let verb = req.method().as_str();
    *operation = match (verb, tail) {
        ("GET", []) => "List",
        ("GET", [_]) => "Get",
        ("PUT", [_]) => "CreateOrUpdate",
        ("PATCH", [_]) => "Update",
        ("DELETE", [_]) => "Delete",
        ("HEAD", [_]) => "CheckExistence",
        _ => return Err(UNSERVED),
    };
    let mut query = std::collections::BTreeMap::new();
    for (k, v) in form_urlencoded::parse(req.uri().query().unwrap_or_default().as_bytes()) {
        if !(k == "api-version" || tail.is_empty() && matches!(k.as_ref(), "$top" | "$skiptoken"))
            || query.insert(k, v).is_some()
        {
            return Err(QUERY);
        }
    }
    if query.get("api-version").map(|v| v.as_ref()) != Some(VERSION) {
        return Err(Error(400, "InvalidApiVersionParameter"));
    }
    if !matches!(verb, "PUT" | "PATCH") && !req.body().is_empty() {
        return Err(INVALID);
    }
    let parent = format!("/subscriptions/{SUBSCRIPTION}");
    let Some(name) = tail.first() else {
        let size = query
            .get("$top")
            .map_or(Ok(100), |s| s.parse::<i64>().map_err(|_| QUERY))?;
        if size < 1 {
            return Err(QUERY);
        }
        return Ok((
            200,
            list(
                tx,
                req,
                &parent,
                size.min(1000),
                query.get("$skiptoken").map(|s| s.as_ref()),
            )?,
        ));
    };
    let name = percent_encoding::percent_decode_str(name)
        .decode_utf8()
        .map_err(|_| INVALID)?;
    if !valid_name(&name) {
        return Err(Error(400, "InvalidResourceName"));
    }
    let id = format!("{parent}/resourceGroups/{name}");
    let key = id.to_ascii_lowercase();
    let prior = tx
        .query_row(
            "SELECT document FROM azure_arm_resources WHERE key=? AND subscription=?
             AND parent=? AND type=?",
            params![key, SUBSCRIPTION, parent, KIND],
            |r| r.get(0),
        )
        .optional()?
        .map(parse)
        .transpose()?;
    match verb {
        "GET" => return Ok((200, prior.ok_or(MISSING)?)),
        "HEAD" => return Ok((204, prior.ok_or(MISSING)?)),
        "DELETE" => {
            if prior.is_none() {
                return Err(MISSING);
            }
            if tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM azure_arm_resources WHERE parent=? OR
             instr(key,?||'/')=1 UNION ALL SELECT 1 FROM azure_arm_references WHERE
             target=?)",
                [&key, &key, &key],
                |r| r.get::<_, bool>(0),
            )? {
                return Err(UNSERVED);
            }
            if tx.execute("DELETE FROM azure_arm_resources WHERE key=?", [key])? != 1 {
                return Err(INTERNAL);
            }
            return Ok((200, Value::Null));
        }
        _ => {}
    }
    let mut doc = payload(req.body(), verb == "PATCH")?;
    let now = time::OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos())
        .map_err(|_| INTERNAL)?
        .format(&time::format_description::well_known::Rfc3339)
        .map_err(|_| INTERNAL)?;
    let system = prior.as_ref().and_then(|v| v.get("systemData"));
    let created = system.and_then(|v| v["createdAt"].as_str()).unwrap_or(&now);
    let creator = system
        .and_then(|v| v["createdBy"].as_str())
        .unwrap_or(actor);
    let audit = json!({"createdAt":created,"createdBy":creator,"createdByType":"User",
        "lastModifiedAt":now,"lastModifiedBy":actor,"lastModifiedByType":"User"});
    let status = if verb == "PATCH" {
        let mut stored = prior.ok_or(MISSING)?;
        if let Some(tags) = doc.get("tags") {
            stored["tags"] = tags.clone()
        }
        doc = stored;
        200
    } else {
        let location = doc["location"]
            .as_str()
            .filter(|s| !s.is_empty())
            .ok_or(Error(400, "LocationRequired"))?
            .replace(' ', "")
            .to_ascii_lowercase();
        if !supported(&location) {
            return Err(Error(400, "LocationNotAvailableForResourceType"));
        }
        doc["location"] = json!(location);
        doc["type"] = json!("Microsoft.Resources/resourceGroups");
        doc["properties"] = json!({"provisioningState":"Succeeded"});
        if let Some(stored) = prior {
            if stored["location"] != location {
                return Err(Error(409, "InvalidResourceGroupLocation"));
            }
            doc["id"] = stored["id"].clone();
            doc["name"] = stored["name"].clone();
            200
        } else {
            doc["id"] = json!(id);
            doc["name"] = json!(name);
            201
        }
    };
    doc["systemData"] = audit;
    let data = doc.to_string();
    if data.len() > 64 * 1024 {
        return Err(INVALID);
    }
    if status == 201 {
        if tx.query_row(
            "SELECT count(*)>=10000 OR count(*) FILTER (WHERE parent=? AND
             type=?)>=100 FROM azure_arm_resources",
            params![parent, KIND],
            |r| r.get::<_, bool>(0),
        )? {
            return Err(FULL);
        }
        let seq = tx.query_row(
            "UPDATE azure_arm_sequence SET next=next+1 WHERE id=1 AND
             next<9223372036854775807 RETURNING next-1",
            [],
            |r| r.get::<_, i64>(0),
        )?;
        tx.execute(
            "INSERT INTO azure_arm_resources VALUES(?,?,?,?,?,?,?,1)",
            params![key, id, SUBSCRIPTION, parent, KIND, data, seq],
        )?;
    } else if tx.execute(
        "UPDATE azure_arm_resources SET document=?,generation=generation+1 WHERE
             key=? AND generation<9223372036854775807",
        params![data, key],
    )? != 1
    {
        return Err(INTERNAL);
    }
    if tx.query_row(
        "SELECT coalesce(sum(length(document)),0) FROM (SELECT document FROM
             azure_arm_resources UNION ALL SELECT document FROM azure_arm_records
             WHERE history='')",
        [],
        |r| r.get::<_, i64>(0),
    )? > 32 << 20
    {
        return Err(FULL);
    }
    Ok((status, doc))
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    actor: &str,
    req: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let mut operation = "";
    let result = (|| -> Result<_> {
        let tx = db.transaction()?;
        let value = serve(&tx, host, actor, req, &mut operation)?;
        tx.commit()?;
        Ok(value)
    })();
    let (status, body) = result.unwrap_or_else(|Error(status, code)| {
        (status, json!({"error":{"code":code,"message":code}}))
    });
    let mut response = Response::builder()
        .status(status)
        .header("content-type", "application/json");
    if !operation.is_empty() {
        response = response.header(
            "X-Simulator-Azure-Operation",
            format!("Microsoft.Resources/ResourceGroups_{operation}"),
        )
    }
    response
        .body(if req.method() == "HEAD" || body.is_null() {
            vec![]
        } else {
            body.to_string().into_bytes()
        })
        .unwrap()
}
