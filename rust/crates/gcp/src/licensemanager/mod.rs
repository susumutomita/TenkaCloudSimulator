//! The regional License Manager v1 configuration API of a project that the
//! operator enrolled. The enrollment stays in the database.
use crate::front::{
    Fault, Result, Values, exhausted, exists, fault, first, missing, one, parameters, plain, seal,
    unseal, unserved, wrong,
};
use crate::{NUMBER, OWNER, PROJECT};
use crate::{message::Members, moment, rest::go_json};
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::Serialize;
use serde_json::{Map, Value, json, value::RawValue};
use sha2::{Digest, Sha256};
use std::collections::BTreeSet;
use std::fmt::Write;
use tenka_sim_core::{Host, schema::Result as Started};
use tenka_sim_rules::gcp::licensemanager::{Fields, Input, Labels, PER_USER, Validated};
use tenka_sim_wire::local::valid_unicode_escapes;

const REGIONS: [&str; 4] = ["asia-northeast1", "europe-west1", "us-central1", "us-east1"];
const PROTOBUF: &str = "type.googleapis.com/google.cloud.licensemanager.v1.";
const MAX_BODY: usize = 32 << 10;
const HOUR: i64 = 3600;

pub fn owns(path: &str) -> bool {
    path.starts_with("/licensemanager/")
}

/// Whether the operator enrolled the project, in this start or an earlier one.
pub fn enabled(db: &Connection) -> rusqlite::Result<bool> {
    let table: bool = db.query_row(
        "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='gcp_lm_projects')",
        [],
        |r| r.get(0),
    )?;
    if !table {
        return Ok(false);
    }
    db.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_lm_projects WHERE project=?)",
        [PROJECT.get()],
        |r| r.get(0),
    )
}

/// Binds the project, and publishes the operations whose change was stored
/// before a stop.
pub fn bind(
    tx: &Transaction<'_>,
    host: &dyn Host,
    enable: bool,
    products: &[String],
) -> Started<()> {
    if enable {
        let mut key = [0u8; 32];
        host.random(&mut key)?;
        tx.execute(
            "INSERT INTO gcp_lm_projects(project,number,owner,page_key) VALUES(?,?,?,?) ON CONFLICT(project) DO NOTHING",
            params![PROJECT, NUMBER, OWNER, key],
        )?;
    }
    if !enabled(tx)? {
        return Ok(());
    }
    let bound: bool = tx.query_row(
        "SELECT number=? AND owner=? AND length(page_key)=32 FROM gcp_lm_projects WHERE project=?",
        [NUMBER.get(), OWNER.get(), PROJECT.get()],
        |r| r.get(0),
    )?;
    if !bound {
        return Err(
            "License Manager project owner or number differs from its stored binding".into(),
        );
    }
    if enable {
        for product in std::iter::once("office-2021").chain(products.iter().map(String::as_str)) {
            tx.execute(
                "INSERT INTO gcp_lm_products VALUES(?,?) ON CONFLICT DO NOTHING",
                [PROJECT.get(), product],
            )?;
        }
    }
    if enrolled(tx)?.len() > 16 {
        return Err("at most 16 local License Manager products may be enrolled per project".into());
    }
    tx.execute(
        "UPDATE gcp_lm_operations SET ended=max(created,?) WHERE ended='' AND scope LIKE ?",
        [
            moment::shortest(host.unix_nanos()),
            format!("projects/{PROJECT}/locations/%"),
        ],
    )?;
    Ok(())
}

fn enrolled(db: &Connection) -> rusqlite::Result<Vec<String>> {
    db.prepare("SELECT product FROM gcp_lm_products WHERE project=? ORDER BY product")?
        .query_map([PROJECT.get()], |r| r.get(0))?
        .collect()
}

pub fn capabilities(db: &Connection) -> rusqlite::Result<Option<Value>> {
    if !enabled(db)? {
        return Ok(None);
    }
    Ok(Some(json!({
        "project": PROJECT, "endpoint": "/_simulator/providers/gcp/licensemanager/v1",
        "reference": "/_simulator/docs/gcp-license-manager.html",
        "regions": REGIONS, "products": enrolled(db)?,
    })))
}

fn denied() -> Fault {
    fault(
        403,
        "PERMISSION_DENIED",
        "The configured project owner is required.",
    )
}
fn absent() -> Fault {
    missing("The requested resource does not exist in this scope.")
}
fn unavailable() -> Fault {
    unserved("This method or option is outside the local License Manager API.")
}

fn is_id(id: &str) -> bool {
    (1..=63).contains(&id.len())
        && id.starts_with(|c: char| c.is_ascii_lowercase())
        && !id.ends_with('-')
        && id
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

#[derive(Clone, Copy, PartialEq)]
enum Verb {
    List,
    Get,
    Create,
    Update,
    Delete,
}

impl Verb {
    fn name(self) -> &'static str {
        match self {
            Self::List => "list",
            Self::Get => "get",
            Self::Create => "create",
            Self::Update => "update",
            Self::Delete => "delete",
        }
    }
}

struct Route {
    scope: String,
    is_operation: bool,
    id: String,
    verb: Verb,
}

impl Route {
    fn collection(&self) -> &'static str {
        if self.is_operation {
            "operations"
        } else {
            "configurations"
        }
    }
    fn target(&self) -> String {
        format!("{}/{}/{}", self.scope, self.collection(), self.id)
    }
}

fn route(method: &str, path: &str) -> Result<Route> {
    let parts: Vec<&str> = path
        .strip_prefix("/licensemanager/v1/")
        .ok_or_else(absent)?
        .split('/')
        .collect();
    let (project, region, collection, id) = match parts[..] {
        ["projects", project, "locations", region, collection] => (project, region, collection, ""),
        ["projects", project, "locations", region, collection, id] => {
            (project, region, collection, id)
        }
        _ => return Err(absent()),
    };
    if !crate::is_ours(project) {
        return Err(denied());
    }
    if !REGIONS.contains(&region) {
        return Err(wrong("Choose a supported License Manager region."));
    }
    let is_operation = match collection {
        "configurations" => false,
        "operations" => true,
        _ => return Err(unavailable()),
    };
    if parts.len() == 6 {
        if id.contains(':') {
            return Err(unavailable());
        }
        if !is_id(id) {
            return Err(wrong("Invalid resource ID."));
        }
    }
    let verb = match (method, id.is_empty(), is_operation) {
        ("GET", true, _) => Verb::List,
        ("GET", false, _) => Verb::Get,
        ("DELETE", false, _) => Verb::Delete,
        ("POST", true, false) => Verb::Create,
        ("PATCH", false, false) => Verb::Update,
        _ => return Err(unavailable()),
    };
    Ok(Route {
        scope: format!("projects/{PROJECT}/locations/{region}"),
        is_operation,
        id: id.into(),
        verb,
    })
}

const NUMERIC: &str = "json;enum-encoding=int";

fn options(raw: &str, route: &Route) -> Result<Values> {
    let values = parameters(raw).ok_or_else(|| wrong("Malformed query parameters."))?;
    let is_list = route.verb == Verb::List;
    let changes = matches!(route.verb, Verb::Create | Verb::Update | Verb::Delete);
    for (name, items) in &values {
        let [value] = items.as_slice() else {
            return Err(wrong("Do not repeat query parameters."));
        };
        let refusal = match name.as_str() {
            "$alt" | "alt" => (!matches!(value.as_str(), "json" | NUMERIC))
                .then(|| wrong("Only JSON is supported.")),
            "configurationId" => {
                (route.verb != Verb::Create).then(|| wrong("Unexpected configurationId."))
            }
            "updateMask" => (route.verb != Verb::Update).then(|| wrong("Unexpected updateMask.")),
            "requestId" => (route.is_operation || !changes || value.is_empty())
                .then(|| wrong("Invalid requestId parameter.")),
            "pageSize" | "pageToken" => {
                (!is_list).then(|| wrong("Pagination is supported only on lists."))
            }
            "filter" | "orderBy" => (!is_list || !value.is_empty()).then(unavailable),
            _ => Some(wrong("Unknown query parameter.")),
        };
        if let Some(refusal) = refusal {
            return Err(refusal);
        }
    }
    Ok(values)
}

/// Objects and scalars only, without repeated members and null.
fn plain_members(raw: &RawValue, depth: usize) -> bool {
    let text = raw.get();
    if depth > 6 || text == "null" || text.starts_with('[') {
        return false;
    }
    if !text.starts_with('{') {
        return true;
    }
    let Ok(Members(pairs)) = serde_json::from_str(text) else {
        return false;
    };
    let mut seen = BTreeSet::new();
    pairs.len() <= 64
        && pairs
            .iter()
            .all(|(name, item)| seen.insert(name) && plain_members(item, depth + 1))
}

/// The one member of an object.
fn only<'a>(value: &'a Value, name: &str) -> Option<&'a Value> {
    value
        .as_object()
        .filter(|o| o.len() == 1)
        .and_then(|o| o.get(name))
}

fn input(body: &[u8]) -> Option<Input> {
    if std::str::from_utf8(body).is_err() || !valid_unicode_escapes(body) {
        return None;
    }
    let raw = serde_json::from_slice::<&RawValue>(body).ok()?;
    if !raw.get().starts_with('{') || !plain_members(raw, 0) {
        return None;
    }
    let members: Map<String, Value> = serde_json::from_str(raw.get()).ok()?;
    let mut input = Input::default();
    for (name, value) in members {
        let text = || value.as_str().map(String::from);
        // Both names of the project are kept as its ID.
        let named = || {
            text().map(|t| match t.strip_prefix(&format!("projects/{NUMBER}/")) {
                Some(rest) => format!("projects/{PROJECT}/{rest}"),
                None => t,
            })
        };
        let count = || only(only(&value, "userCountBilling")?, "userCount")?.as_i64();
        match name.as_str() {
            "name" => input.name = Some(named()?),
            "displayName" => input.display_name = Some(text()?),
            "product" => input.product = Some(named()?),
            // The client library of Google asks for enums as numbers.
            "licenseType" if value == json!(1) => input.license_type = Some(PER_USER.into()),
            "licenseType" => input.license_type = Some(text()?),
            "currentBillingInfo" => input.current = Some(count()?),
            "nextBillingInfo" => input.next = Some(count()?),
            "labels" => {
                let labels = input.labels.insert(Labels::new());
                for (key, label) in value.as_object()? {
                    labels.insert(key.clone(), label.as_str()?.into());
                }
            }
            _ => return None,
        }
    }
    Some(input)
}

fn month(nanos: i128) -> String {
    moment::shortest(nanos)[..7].into()
}

/// A month as the rules compare it.
fn split(month: &str) -> Result<(i32, u8)> {
    month
        .split_once('-')
        .and_then(|(year, month)| Some((year.parse().ok()?, month.parse().ok()?)))
        .ok_or_else(|| "a stored configuration without a month".into())
}

fn billing(count: i64) -> Value {
    json!({"userCountBilling": {"userCount": count}})
}

/// What a request gave, as Go wrote it: a receipt keeps the hash of this text.
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Asked<'a> {
    name: &'a Option<String>,
    display_name: &'a Option<String>,
    product: &'a Option<String>,
    license_type: &'a Option<String>,
    current_billing_info: Option<Value>,
    next_billing_info: Option<Value>,
    labels: &'a Option<Labels>,
}

impl<'a> From<&'a Input> for Asked<'a> {
    fn from(v: &'a Input) -> Self {
        Self {
            name: &v.name,
            display_name: &v.display_name,
            product: &v.product,
            license_type: &v.license_type,
            current_billing_info: v.current.map(billing),
            next_billing_info: v.next.map(billing),
            labels: &v.labels,
        }
    }
}

struct Configuration {
    name: String,
    product: String,
    created: String,
    updated: String,
    fields: Fields,
}

impl Configuration {
    fn wire(&self) -> Value {
        let mut out = json!({
            "name": self.name, "displayName": self.fields.display_name, "product": self.product,
            "licenseType": PER_USER, "currentBillingInfo": billing(self.fields.current),
            "nextBillingInfo": billing(self.fields.next), "createTime": self.created,
            "updateTime": self.updated, "state": "STATE_ACTIVE",
        });
        if !self.fields.labels.is_empty() {
            out["labels"] = json!(self.fields.labels);
        }
        out
    }
}

fn read(tx: &Transaction<'_>, name: &str, now: i128) -> Result<Configuration> {
    let (raw, stored): (Vec<u8>, String) = tx
        .query_row(
            "SELECT doc,month FROM gcp_lm_configurations WHERE name=?",
            [name],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?
        .ok_or_else(absent)?;
    let saved: Value = serde_json::from_slice(&raw)?;
    let text = |member: &str| saved[member].as_str().unwrap_or_default().to_owned();
    let count = |member: &str| {
        saved[member]["userCountBilling"]["userCount"]
            .as_i64()
            .filter(|n| (1..=5000).contains(n))
    };
    let (Some(current), Some(next)) = (count("currentBillingInfo"), count("nextBillingInfo"))
    else {
        return Err("a stored configuration is not valid".into());
    };
    let fields = Fields {
        display_name: text("displayName"),
        labels: serde_json::from_value(saved.get("labels").cloned().unwrap_or_else(|| json!({})))?,
        current,
        next,
    };
    Ok(Configuration {
        name: name.into(),
        product: text("product"),
        created: text("createTime"),
        updated: text("updateTime"),
        fields: fields.project(split(&stored)?, split(&month(now))?),
    })
}

struct Operation {
    name: String,
    target: String,
    verb: String,
    created: String,
    ended: String,
    result: Value,
}

impl Operation {
    fn wire(&self) -> Value {
        let mut out = json!({
            "name": self.name, "done": !self.ended.is_empty(),
            "metadata": {
                "@type": format!("{PROTOBUF}OperationMetadata"), "createTime": self.created,
                "target": self.target, "verb": self.verb, "apiVersion": "v1",
            },
        });
        if !self.ended.is_empty() {
            out["metadata"]["endTime"] = self.ended.clone().into();
            out["response"] = self.result.clone();
        }
        out
    }
}

fn operation(tx: &Transaction<'_>, name: &str) -> Result<Operation> {
    let (target, verb, created, ended, result): (String, String, String, String, Vec<u8>) = tx
        .query_row(
            "SELECT target,verb,created,ended,result FROM gcp_lm_operations WHERE name=?",
            [name],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?, r.get(4)?)),
        )
        .optional()?
        .ok_or_else(absent)?;
    Ok(Operation {
        name: name.into(),
        target,
        verb,
        created,
        ended,
        result: serde_json::from_slice(&result)?,
    })
}

const HIDDEN: &str = "(SELECT name FROM gcp_lm_hidden_operations)";

/// Reads or forgets an operation. A request ID that is still kept owns the
/// result, so that operation is only hidden.
fn visit(tx: &Transaction<'_>, route: &Route, now: i128) -> Result<Value> {
    let name = route.target();
    let mut found = operation(tx, &name)?;
    if tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_lm_hidden_operations WHERE name=?)",
        [&name],
        |r| r.get(0),
    )? {
        return Err(absent());
    }
    if found.ended.is_empty() {
        found.ended = moment::shortest(now).max(found.created.clone());
        one(tx.execute(
            "UPDATE gcp_lm_operations SET ended=? WHERE name=?",
            [&found.ended, &name],
        )?)?;
    }
    if route.verb == Verb::Get {
        return Ok(found.wire());
    }
    let kept: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_lm_requests WHERE op=? AND retain_until>?)",
        params![name, seconds(now)],
        |r| r.get(0),
    )?;
    one(if kept {
        tx.execute(
            "INSERT INTO gcp_lm_hidden_operations(name) VALUES(?)",
            [&name],
        )?
    } else {
        tx.execute("DELETE FROM gcp_lm_operations WHERE name=?", [&name])?
    })?;
    Ok(json!({}))
}

fn seconds(nanos: i128) -> i64 {
    nanos.div_euclid(moment::SECOND) as i64
}

fn is_uuid_v4(id: &str) -> bool {
    let b = id.as_bytes();
    b.len() == 36
        && b.iter().enumerate().all(|(i, c)| match i {
            8 | 13 | 18 | 23 => *c == b'-',
            _ => c.is_ascii_hexdigit(),
        })
        && b[14] == b'4'
        && matches!(b[19], b'8' | b'9' | b'a' | b'b' | b'A' | b'B')
}

fn hex(bytes: &[u8]) -> String {
    bytes.iter().fold(String::new(), |mut text, byte| {
        let _ = write!(text, "{byte:02x}");
        text
    })
}

/// A receipt makes a repeated request answer with the first operation.
fn receipt(
    tx: &Transaction<'_>,
    scope: &str,
    id: &str,
    fingerprint: &str,
) -> Result<Option<Operation>> {
    if !is_uuid_v4(id) {
        return Err(wrong("requestId must be a nonzero UUIDv4."));
    }
    let old: Option<(String, String)> = tx
        .query_row(
            "SELECT fingerprint,op FROM gcp_lm_requests WHERE scope=? AND request_id=?",
            [scope, &id.to_lowercase()],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?;
    if let Some((stored, op)) = old {
        if stored != fingerprint {
            return Err(wrong("requestId was already used for different input."));
        }
        return operation(tx, &op).map(Some);
    }
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM gcp_lm_requests WHERE scope=?",
        [scope],
        |r| r.get(0),
    )?;
    if count >= 1024 {
        return Err(exhausted(
            "The local hourly request receipt limit was reached.",
        ));
    }
    Ok(None)
}

fn mutate(
    tx: &Transaction<'_>,
    host: &dyn Host,
    route: &Route,
    values: &Values,
    given: Option<Input>,
    now: i128,
) -> Result<Operation> {
    let (scope, target) = (&route.scope, route.target());
    let (mask, request) = (first(values, "updateMask"), first(values, "requestId"));
    let v = given.unwrap_or_default();
    let asked = (&target, route.verb.name(), mask, Asked::from(&v));
    let fingerprint = hex(&Sha256::digest(go_json(&asked)?));
    tx.execute(
        "DELETE FROM gcp_lm_requests WHERE scope=? AND retain_until<=?",
        params![scope, seconds(now)],
    )?;
    tx.execute(
        &format!("DELETE FROM gcp_lm_operations WHERE scope=? AND name IN {HIDDEN} AND NOT EXISTS (SELECT 1 FROM gcp_lm_requests r WHERE r.op=gcp_lm_operations.name)"),
        [scope],
    )?;
    if !request.is_empty()
        && let Some(first) = receipt(tx, scope, request, &fingerprint)?
    {
        return Ok(first);
    }
    let count: i64 = tx.query_row(
        &format!("SELECT count(*) FROM gcp_lm_operations WHERE scope=? AND name NOT IN {HIDDEN}"),
        [scope],
        |r| r.get(0),
    )?;
    if count >= 256 {
        return Err(exhausted(
            "Remove completed regional operations before submitting another mutation.",
        ));
    }
    let stamp = moment::shortest(now);
    let checked = Validated::try_from(v).map_err(wrong)?;
    let mut result = json!({"@type": "type.googleapis.com/google.protobuf.Empty"});
    if route.verb == Verb::Create {
        let (product, fields) = checked
            .create(scope, &target, &enrolled(tx)?)
            .map_err(wrong)?;
        let taken: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM gcp_lm_configurations WHERE name=? OR (scope=? AND product=?))",
            [&target, scope, &product],
            |r| r.get(0),
        )?;
        if taken {
            return Err(exists(
                "This configuration ID or regional product is already configured.",
            ));
        }
        let new = Configuration {
            name: target.clone(),
            product,
            created: stamp.clone(),
            updated: stamp.clone(),
            fields,
        };
        result = new.wire();
        one(tx.execute(
            "INSERT INTO gcp_lm_configurations VALUES(?,?,?,?,?)",
            params![
                target,
                scope,
                new.product,
                month(now),
                result.to_string().as_bytes()
            ],
        )?)?;
    } else {
        let mut saved = read(tx, &target, now)?;
        if route.verb == Verb::Update {
            saved.fields = checked
                .update(&target, &saved.product, saved.fields, mask)
                .map_err(wrong)?;
            saved.updated.clone_from(&stamp);
            result = saved.wire();
            one(tx.execute(
                "UPDATE gcp_lm_configurations SET doc=?,month=? WHERE name=?",
                params![result.to_string().as_bytes(), month(now), target],
            )?)?;
        } else {
            one(tx.execute("DELETE FROM gcp_lm_configurations WHERE name=?", [&target])?)?;
        }
    }
    if route.verb != Verb::Delete {
        result["@type"] = format!("{PROTOBUF}Configuration").into();
    }
    let new = Operation {
        name: format!(
            "{scope}/operations/op-{}",
            tenka_sim_core::id::random_hex::<16>(host)?
        ),
        target,
        verb: route.verb.name().into(),
        created: stamp,
        ended: String::new(),
        result,
    };
    one(tx.execute(
        "INSERT INTO gcp_lm_operations(name,scope,target,verb,created,result) VALUES(?,?,?,?,?,?)",
        params![
            new.name,
            scope,
            new.target,
            new.verb,
            new.created,
            new.result.to_string().as_bytes()
        ],
    )?)?;
    if !request.is_empty() {
        one(tx.execute(
            "INSERT INTO gcp_lm_requests VALUES(?,?,?,?,?)",
            params![
                scope,
                request.to_lowercase(),
                fingerprint,
                new.name,
                seconds(now) + HOUR
            ],
        )?)?;
    }
    Ok(new)
}

fn list(tx: &Transaction<'_>, route: &Route, values: &Values, now: i128) -> Result<Value> {
    let mut limit = 50;
    let size = first(values, "pageSize");
    if !size.is_empty() {
        let n: i64 = size
            .parse()
            .ok()
            .filter(|n| *n >= 0)
            .ok_or_else(|| wrong("Invalid pageSize."))?;
        if n > 0 {
            limit = n.min(100) as usize;
        }
    }
    let key: Vec<u8> = tx.query_row(
        "SELECT page_key FROM gcp_lm_projects WHERE project=?",
        [PROJECT.get()],
        |r| r.get(0),
    )?;
    let place = format!("{}\n{}\n", route.scope, route.collection());
    let token = first(values, "pageToken");
    let mut after = String::new();
    if !token.is_empty() {
        if token.len() > 1024 || !crate::front::is_sealed(token) {
            return Err(wrong("Invalid page token."));
        }
        after = unseal(&key, token)
            .and_then(|raw| String::from_utf8(raw).ok())
            .and_then(|text| text.strip_prefix(&place).map(String::from))
            .ok_or_else(|| wrong("Page token belongs to a different list."))?;
    }
    let source = if route.is_operation {
        format!("gcp_lm_operations WHERE name NOT IN {HIDDEN} AND")
    } else {
        "gcp_lm_configurations WHERE".into()
    };
    let mut names = tx
        .prepare(&format!(
            "SELECT name FROM {source} scope=? AND name>? ORDER BY name LIMIT ?"
        ))?
        .query_map(params![route.scope, after, limit as i64 + 1], |r| {
            r.get::<_, String>(0)
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut reply = json!({});
    if names.len() > limit {
        names.truncate(limit);
        let last = names.last().map_or("", String::as_str);
        reply["nextPageToken"] = seal(&key, format!("{place}{last}").as_bytes()).into();
    }
    reply[route.collection()] = names
        .iter()
        .map(|name| {
            Ok(if route.is_operation {
                operation(tx, name)?.wire()
            } else {
                read(tx, name, now)?.wire()
            })
        })
        .collect::<Result<Vec<_>>>()?
        .into();
    Ok(reply)
}

/// Writes the enums of the messages as numbers. Labels stay as they are.
fn numbers(message: &mut Value) {
    if message["licenseType"] == PER_USER && message["state"] == "STATE_ACTIVE" {
        message["licenseType"] = 1.into();
        message["state"] = 1.into();
    }
    if let Some(response) = message.get_mut("response") {
        numbers(response);
    }
    for member in ["operations", "configurations"] {
        if let Some(items) = message.get_mut(member).and_then(Value::as_array_mut) {
            items.iter_mut().for_each(numbers);
        }
    }
}

fn answer(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Result<Value> {
    if subject != OWNER {
        return Err(denied());
    }
    let mut route = route(request.method().as_str(), request.uri().path())?;
    if !enabled(db)? {
        return Err(fault(
            403,
            "PERMISSION_DENIED",
            "License Manager is not enabled for this local project.",
        ));
    }
    let values = options(request.uri().query().unwrap_or(""), &route)?;
    let body = request.body();
    let mut given = None;
    if matches!(route.verb, Verb::Create | Verb::Update) {
        if route.verb == Verb::Create {
            route.id = first(&values, "configurationId").into();
            if !is_id(&route.id) {
                return Err(wrong("Supply a valid configurationId."));
            }
        }
        if !crate::rest::is_json(request.headers()) {
            return Err(wrong("Use application/json."));
        }
        if body.len() > MAX_BODY {
            return Err(wrong("Configuration body is over limit or unreadable."));
        }
        let parsed = input(body)
            .ok_or_else(|| wrong("Supply one configuration object with supported fields."))?;
        // The values are checked before the state is looked at.
        Validated::try_from(parsed.clone()).map_err(wrong)?;
        given = Some(parsed);
    } else if !body.is_empty() {
        return Err(wrong("This request has no body."));
    }
    let now = host.unix_nanos();
    let tx = db.transaction()?;
    let mut publish = None;
    let mut reply = if route.verb == Verb::List {
        list(&tx, &route, &values, now)?
    } else if route.is_operation {
        visit(&tx, &route, now)?
    } else if route.verb == Verb::Get {
        read(&tx, &route.target(), now)?.wire()
    } else {
        let admitted = mutate(&tx, host, &route, &values, given, now)?;
        let reply = admitted.wire();
        publish = admitted.ended.is_empty().then_some(admitted.name);
        reply
    };
    tx.commit()?;
    if let Some(name) = publish {
        // The change and its result are stored. The next read of the operation
        // shows them, also when this statement fails.
        let _ = db.execute(
            "UPDATE gcp_lm_operations SET ended=? WHERE name=? AND ended=''",
            [moment::shortest(host.unix_nanos()), name],
        );
    }
    if first(&values, "$alt") == NUMERIC || first(&values, "alt") == NUMERIC {
        numbers(&mut reply);
    }
    Ok(reply)
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    plain(
        answer(db, host, subject, request),
        "The local operation could not be completed.",
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    /// A receipt that Go wrote must answer a request that is repeated in Rust.
    #[test]
    fn a_request_is_written_as_go_writes_it_for_its_hash() {
        let given = input(br#"{"displayName":"a&b","nextBillingInfo":{"userCountBilling":{"userCount":9}},"labels":{}}"#);
        assert_eq!(
            go_json(&Asked::from(&given.unwrap())).unwrap(),
            r#"{"name":null,"displayName":"a\u0026b","product":null,"licenseType":null,"currentBillingInfo":null,"nextBillingInfo":{"userCountBilling":{"userCount":9}},"labels":{}}"#
        );
    }
}
