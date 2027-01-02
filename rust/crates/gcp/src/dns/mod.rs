//! The native Cloud DNS v1 control plane of the local project. There is no DNS
//! listener, no propagation and no resolver.
use crate::front::{Values, blank, first, is_sealed, parameters, seal, unseal};
use crate::moment;
use crate::{OWNER, PROJECT};
use http::{Method, Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::dns::{self as rules, Change, Record, ZoneInput};
use tenka_sim_wire::google_azure_json::{Protocol, Shape};

const MAX_BODY: usize = 256 << 10;
const MAX_STATE: i64 = 2 << 20;

pub fn owns(path: &str) -> bool {
    path == "/dns/v1" || path.starts_with("/dns/v1/")
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    Ok(Some(json!({
        "console": true, "api": "dns.v1", "project": PROJECT,
        "endpoint": format!("/_simulator/providers/gcp/dns/v1/projects/{PROJECT}/managedZones"),
        "operations": ["managedZones.list", "managedZones.create", "managedZones.get", "resourceRecordSets.list", "changes.create", "changes.list"],
    })))
}

/// The HTTP code, the reason and the message.
#[derive(Debug)]
struct Fault(u16, &'static str, String);
type Result<T> = std::result::Result<T, Fault>;

fn bad(message: impl Into<String>) -> Fault {
    Fault(400, "invalid", message.into())
}
fn absent() -> Fault {
    Fault(404, "notFound", "Requested resource not found.".into())
}
fn broken() -> Fault {
    Fault(
        500,
        "internalError",
        "Local Cloud DNS state operation failed.".into(),
    )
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
impl From<rules::Error> for Fault {
    fn from(error: rules::Error) -> Self {
        match error {
            rules::Error::Invalid(message) => bad(message),
            rules::Error::AlreadyExists => Self(
                409,
                "alreadyExists",
                "Requested resource already exists.".into(),
            ),
            rules::Error::PreconditionFailed => Self(
                412,
                "preconditionFailed",
                "Deletion must match the existing RRset exactly.".into(),
            ),
            rules::Error::QuotaExceeded => Self(
                429,
                "quotaExceeded",
                "The finite local Cloud DNS storage budget is exhausted.".into(),
            ),
            rules::Error::ContainerNotEmpty => Self(
                400,
                "containerNotEmpty",
                "Remove all user RRsets before deleting the zone.".into(),
            ),
        }
    }
}

const RECORD: Shape<'static> = Shape::Object(&[
    ("kind", Shape::Text),
    ("name", Shape::Text),
    ("type", Shape::Text),
    ("ttl", Shape::Integer),
    ("rrdatas", Shape::List(&Shape::Text)),
]);
const ZONE: &[(&str, Shape<'static>)] = &[
    ("name", Shape::Text),
    ("dnsName", Shape::Text),
    ("description", Shape::Text),
    ("visibility", Shape::Text),
    ("kind", Shape::Text),
];
const CHANGE: &[(&str, Shape<'static>)] = &[
    ("additions", Shape::List(&RECORD)),
    ("deletions", Shape::List(&RECORD)),
    ("kind", Shape::Text),
];

fn object(body: &[u8], fields: &[(&str, Shape<'_>)]) -> Result<Value> {
    Protocol::Google
        .object(body, "request", fields)
        .map_err(|_| bad("Malformed JSON, duplicate member or unsupported field."))
}

fn text<'a>(object: &'a Value, member: &str) -> &'a str {
    object[member].as_str().unwrap_or("")
}

fn records(list: &Value) -> Vec<Record> {
    let record = |item: &Value| Record {
        kind: text(item, "kind").into(),
        name: text(item, "name").into(),
        rr_type: text(item, "type").into(),
        ttl: item["ttl"].as_i64(),
        data: item["rrdatas"]
            .as_array()
            .into_iter()
            .flatten()
            .map(|v| v.as_str().unwrap_or("").into())
            .collect(),
    };
    list.as_array().into_iter().flatten().map(record).collect()
}

fn resource(record: &Record) -> Value {
    json!({
        "kind": record.kind, "name": record.name, "type": record.rr_type,
        "ttl": record.ttl, "rrdatas": record.data,
    })
}

fn one(changed: usize) -> Result<()> {
    if changed == 1 { Ok(()) } else { Err(broken()) }
}

struct Zone {
    id: i64,
    name: String,
    domain: String,
    description: String,
    created: String,
}

impl Zone {
    fn of(row: &rusqlite::Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            id: row.get(0)?,
            name: row.get(1)?,
            domain: row.get(2)?,
            description: row.get(3)?,
            created: row.get(4)?,
        })
    }
    fn resource(&self) -> Value {
        json!({
            "kind": "dns#managedZone", "id": self.id.to_string(), "name": self.name,
            "dnsName": self.domain, "description": self.description, "visibility": "public",
            "creationTime": self.created, "nameServers": ["ns1.tenkacloud.invalid."],
        })
    }
}

/// Names begin with a letter, so a number never names another zone.
fn zone(tx: &Transaction<'_>, name: &str) -> Result<Zone> {
    tx.query_row(
        "SELECT id,name,dns_name,description,created FROM gcp_dns_zones WHERE project=?1 AND (name=?2 OR CAST(id AS TEXT)=?2)",
        [PROJECT.get(), name],
        Zone::of,
    )
    .optional()?
    .ok_or_else(absent)
}

fn stored(tx: &Transaction<'_>, zone: i64) -> Result<Vec<Record>> {
    tx.prepare("SELECT name,type,ttl,data FROM gcp_dns_rrsets WHERE zone=? ORDER BY name,type")?
        .query_map([zone], |r| {
            Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get::<_, String>(3)?))
        })?
        .map(|row| {
            let (name, rr_type, ttl, data) = row?;
            Ok(Record {
                kind: "dns#resourceRecordSet".into(),
                name,
                rr_type,
                ttl: Some(ttl),
                data: serde_json::from_str(&data)?,
            })
        })
        .collect()
}

fn insert(tx: &Transaction<'_>, zone: i64, record: &Record) -> Result<()> {
    one(tx.execute(
        "INSERT INTO gcp_dns_rrsets(zone,name,type,ttl,data) VALUES(?,?,?,?,?)",
        params![
            zone,
            record.name,
            record.rr_type,
            record.ttl,
            serde_json::to_string(&record.data)?
        ],
    )?)
}

/// The budget keeps room for the receipts of deletions: a record in a receipt
/// takes less than what it reserved, so that a full zone can be emptied.
fn budget(tx: &Transaction<'_>) -> Result<()> {
    let bytes: i64 = tx.query_row(
        "SELECT
         (SELECT COALESCE(SUM(length(CAST(document AS BLOB))),0) FROM gcp_dns_history) +
         (SELECT COALESCE(SUM(2*(length(CAST(data AS BLOB))+length(name)+length(type)+256)),0) FROM gcp_dns_rrsets) +
         (SELECT COALESCE(SUM(length(CAST(description AS BLOB))+length(name)+length(dns_name)+128),0) FROM gcp_dns_zones)",
        [],
        |r| r.get(0),
    )?;
    if bytes > MAX_STATE {
        return Err(rules::Error::QuotaExceeded.into());
    }
    Ok(())
}

fn create(tx: &Transaction<'_>, given: &Value, now: i128) -> Result<Value> {
    let name = text(given, "name");
    let domain = text(given, "dnsName");
    let exists = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_dns_zones WHERE project=? AND name=?)",
        [PROJECT.get(), name],
        |r| r.get(0),
    )?;
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM gcp_dns_zones WHERE project=?",
        [PROJECT.get()],
        |r| r.get(0),
    )?;
    let input = ZoneInput {
        name,
        dns_name: domain,
        description: given["description"].as_str(),
        visibility: text(given, "visibility"),
        kind: text(given, "kind"),
    };
    let initial = input.create(exists, count as usize)?;
    let mut zone = Zone {
        id: 0,
        name: name.into(),
        domain: domain.into(),
        description: text(given, "description").into(),
        created: moment::shortest(now),
    };
    one(tx.execute(
        "INSERT INTO gcp_dns_zones(project,name,dns_name,description,created) VALUES(?,?,?,?,?)",
        [
            PROJECT.get(),
            &zone.name,
            &zone.domain,
            &zone.description,
            &zone.created,
        ],
    )?)?;
    zone.id = tx.last_insert_rowid();
    for record in &initial {
        insert(tx, zone.id, record)?;
    }
    budget(tx)?;
    Ok(zone.resource())
}

fn change(tx: &Transaction<'_>, zone: &Zone, change: &Change, now: i128) -> Result<Value> {
    let (count, sequence): (i64, i64) = tx.query_row(
        "SELECT count(*),COALESCE(MAX(seq),0)+1 FROM gcp_dns_history WHERE zone=?",
        [zone.id],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    change.apply(&zone.domain, &stored(tx, zone.id)?, count as usize)?;
    for record in change.deletions() {
        one(tx.execute(
            "DELETE FROM gcp_dns_rrsets WHERE zone=? AND name=? AND type=?",
            params![zone.id, record.name, record.rr_type],
        )?)?;
    }
    for record in change.additions() {
        insert(tx, zone.id, record)?;
    }
    let list = |records: &[Record]| records.iter().map(resource).collect::<Vec<_>>();
    // "done" is the local commit. It never says that a name is served.
    let receipt = json!({
        "kind": "dns#change", "id": sequence.to_string(), "startTime": moment::shortest(now),
        "status": "done", "isServing": false,
        "additions": list(change.additions()), "deletions": list(change.deletions()),
    });
    one(tx.execute(
        "INSERT INTO gcp_dns_history(zone,seq,document) VALUES(?,?,?)",
        params![zone.id, sequence, receipt.to_string()],
    )?)?;
    budget(tx)?;
    Ok(receipt)
}

#[derive(Serialize, Deserialize)]
struct Cursor {
    scope: String,
    offset: usize,
}

fn page(
    tx: &Transaction<'_>,
    items: &[Value],
    kind: &str,
    scope: &str,
    query: &Values,
) -> Result<Value> {
    let mut size = 50;
    if query.contains_key("maxResults") {
        size = first(query, "maxResults")
            .parse()
            .ok()
            .filter(|n| (1..=100).contains(n))
            .ok_or_else(|| bad("maxResults must be 1..100."))?;
    }
    let filters: Vec<_> = query
        .iter()
        .filter(|(k, _)| {
            !matches!(
                k.as_str(),
                "maxResults" | "pageToken" | "alt" | "prettyPrint"
            )
        })
        .collect();
    let scope = format!("{PROJECT}/{scope}?{}", serde_json::to_string(&filters)?);
    let key: Vec<u8> = tx.query_row("SELECT key FROM gcp_dns_authority", [], |r| r.get(0))?;
    let mut offset = 0;
    if query.contains_key("pageToken") {
        let token = first(query, "pageToken");
        if token.len() > 4096 || !is_sealed(token) {
            return Err(bad("Invalid pageToken."));
        }
        offset = unseal(&key, token)
            .and_then(|raw| serde_json::from_slice::<Cursor>(&raw).ok())
            .filter(|c| c.scope == scope && (1..=items.len()).contains(&c.offset))
            .ok_or_else(|| bad("pageToken does not match this collection/filter/generation."))?
            .offset;
    }
    let end = (offset + size).min(items.len());
    let mut reply = json!({});
    reply[kind] = items[offset..end].into();
    if end < items.len() {
        let cursor = serde_json::to_vec(&Cursor { scope, offset: end })?;
        reply["nextPageToken"] = seal(&key, &cursor).into();
    }
    Ok(reply)
}

/// Labels from the root towards the leaf, then the record type.
fn order(record: &Record) -> String {
    let mut labels: Vec<&str> = record.name.trim_end_matches('.').split('.').collect();
    labels.reverse();
    format!("{}/{}", labels.join("."), record.rr_type)
}

fn known(rr_type: &str) -> bool {
    matches!(
        rr_type,
        "A" | "AAAA" | "CNAME" | "NS" | "SOA" | "PTR" | "MX" | "SRV" | "TXT"
    )
}

fn options(raw: &str, call: &Call<'_>) -> Result<Values> {
    let values = parameters(raw).ok_or_else(|| bad("Malformed query."))?;
    let own: &[&str] = match call {
        Call::Zones => &["dnsName", "maxResults", "pageToken"],
        Call::Changes(_) => &["sortBy", "sortOrder", "maxResults", "pageToken"],
        Call::Records(_) => &["name", "type", "maxResults", "pageToken"],
        _ => &[],
    };
    for (name, items) in &values {
        let system = matches!(name.as_str(), "alt" | "prettyPrint");
        if items.len() != 1 || !system && !own.contains(&name.as_str()) {
            return Err(bad(format!(
                "Unsupported or repeated query parameter: {name}"
            )));
        }
        if name == "alt" && items[0] != "json"
            || name == "prettyPrint" && !matches!(items[0].as_str(), "true" | "false")
        {
            return Err(bad("Unsupported system parameter value."));
        }
    }
    if !matches!(first(&values, "sortBy"), "" | "changeSequence") {
        return Err(bad("Only changeSequence sorting is supported."));
    }
    if !matches!(first(&values, "sortOrder"), "" | "ascending" | "descending") {
        return Err(bad("Invalid sortOrder."));
    }
    for name in ["dnsName", "name"] {
        if values.contains_key(name) && !rules::domain(first(&values, name)) {
            return Err(bad(format!("{name} must be an absolute lowercase domain.")));
        }
    }
    if values.contains_key("type")
        && (first(&values, "name").is_empty() || !known(first(&values, "type")))
    {
        return Err(bad("type requires name and a supported RRset type."));
    }
    Ok(values)
}

enum Call<'a> {
    CreateZone,
    Zones,
    Zone(&'a str),
    DeleteZone(&'a str),
    CreateChange(&'a str),
    Changes(&'a str),
    Change(&'a str, &'a str),
    Records(&'a str),
    Record(&'a str, &'a str, &'a str),
}

fn route<'a>(method: &Method, parts: &[&'a str]) -> Option<Call<'a>> {
    let ["dns", "v1", "projects", _, "managedZones", rest @ ..] = parts else {
        return None;
    };
    Some(match (method.as_str(), rest) {
        ("POST", []) => Call::CreateZone,
        ("GET", []) => Call::Zones,
        ("GET", [zone]) => Call::Zone(zone),
        ("DELETE", [zone]) => Call::DeleteZone(zone),
        ("POST", [zone, "changes"]) => Call::CreateChange(zone),
        ("GET", [zone, "changes"]) => Call::Changes(zone),
        ("GET", [zone, "changes", change]) => Call::Change(zone, change),
        ("GET", [zone, "rrsets"]) => Call::Records(zone),
        ("GET", [zone, "rrsets", name, rr_type]) => Call::Record(zone, name, rr_type),
        _ => return None,
    })
}

fn answer(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Result<Option<Value>> {
    if subject.is_empty() {
        return Err(Fault(
            401,
            "required",
            "An authenticated local actor is required.".into(),
        ));
    }
    if subject != OWNER {
        return Err(Fault(
            403,
            "forbidden",
            "Only the configured local project owner may access Cloud DNS; this is not Google IAM."
                .into(),
        ));
    }
    let path: Vec<String> = request.uri().path()[1..]
        .split('/')
        .map(|part| {
            crate::rest::decode(part, false)
                .filter(|v| !v.is_empty() && !v.contains('/'))
                .ok_or_else(|| bad("Invalid resource path."))
        })
        .collect::<Result<_>>()?;
    let parts: Vec<&str> = path.iter().map(String::as_str).collect();
    if parts.len() >= 5 && parts[2] == "projects" && parts[3] != PROJECT {
        return Err(Fault(
            403,
            "forbidden",
            "Project is outside the configured local scope.".into(),
        ));
    }
    let call = route(request.method(), &parts).ok_or_else(|| {
        Fault(
            501,
            "notImplemented",
            "This Cloud DNS method/path is not supported by the local simulator.".into(),
        )
    })?;
    let query = options(request.uri().query().unwrap_or(""), &call)?;
    let body = request.body();
    if body.len() > MAX_BODY {
        return Err(bad("Request exceeds the 256 KiB body budget."));
    }
    if request.method() != Method::POST && !blank(body) {
        return Err(bad("This method requires an empty body."));
    }
    let now = host.unix_nanos();
    let tx = db.transaction()?;
    let reply = match call {
        Call::CreateZone => create(&tx, &object(body, ZONE)?, now)?,
        Call::Zones => {
            let wanted = first(&query, "dnsName");
            let zones = tx
                .prepare(
                    "SELECT id,name,dns_name,description,created FROM gcp_dns_zones WHERE project=? ORDER BY name",
                )?
                .query_map([PROJECT.get()], Zone::of)?
                .collect::<rusqlite::Result<Vec<_>>>()?;
            let items: Vec<Value> = zones
                .iter()
                .filter(|z| wanted.is_empty() || z.domain == wanted)
                .map(Zone::resource)
                .collect();
            page(&tx, &items, "managedZones", "zones", &query)?
        }
        Call::Zone(name) => zone(&tx, name)?.resource(),
        Call::DeleteZone(name) => {
            let zone = zone(&tx, name)?;
            rules::delete_zone(&zone.domain, &stored(&tx, zone.id)?)?;
            one(tx.execute("DELETE FROM gcp_dns_zones WHERE id=?", [zone.id])?)?;
            tx.commit()?;
            return Ok(None);
        }
        Call::CreateChange(name) => {
            let given = object(body, CHANGE)?;
            let checked = Change::new(
                text(&given, "kind"),
                records(&given["additions"]),
                records(&given["deletions"]),
            )?;
            change(&tx, &zone(&tx, name)?, &checked, now)?
        }
        Call::Changes(name) => {
            let zone = zone(&tx, name)?;
            let mut items = tx
                .prepare("SELECT document FROM gcp_dns_history WHERE zone=? ORDER BY seq")?
                .query_map([zone.id], |r| r.get::<_, String>(0))?
                .map(|document| Ok(serde_json::from_str(&document?)?))
                .collect::<Result<Vec<Value>>>()?;
            if first(&query, "sortOrder") == "descending" {
                items.reverse();
            }
            let scope = format!("zone/{}/changes", zone.id);
            page(&tx, &items, "changes", &scope, &query)?
        }
        Call::Change(name, id) => {
            let zone = zone(&tx, name)?;
            let document: String = tx
                .query_row(
                    "SELECT document FROM gcp_dns_history WHERE zone=? AND CAST(seq AS TEXT)=?",
                    params![zone.id, id],
                    |r| r.get(0),
                )
                .optional()?
                .ok_or_else(absent)?;
            serde_json::from_str(&document)?
        }
        Call::Records(name) => {
            let zone = zone(&tx, name)?;
            let (wanted, rr_type) = (first(&query, "name"), first(&query, "type"));
            let mut found = stored(&tx, zone.id)?;
            found.retain(|r| {
                (wanted.is_empty() || r.name == wanted)
                    && (rr_type.is_empty() || r.rr_type == rr_type)
            });
            found.sort_by_key(order);
            let items: Vec<Value> = found.iter().map(resource).collect();
            page(
                &tx,
                &items,
                "rrsets",
                &format!("zone/{}/rrsets", zone.id),
                &query,
            )?
        }
        Call::Record(name, record, rr_type) => {
            let zone = zone(&tx, name)?;
            stored(&tx, zone.id)?
                .iter()
                .find(|r| r.name == record && r.rr_type == rr_type)
                .map(resource)
                .ok_or_else(absent)?
        }
    };
    tx.commit()?;
    Ok(Some(reply))
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    match answer(db, host, subject, request) {
        Ok(Some(body)) => crate::rest::reply(200, &body),
        Ok(None) => {
            let mut empty = crate::rest::reply(200, &Value::Null);
            empty.body_mut().clear();
            empty
        }
        Err(Fault(code, reason, message)) => crate::rest::reply(
            code,
            &json!({"error": {
                "code": code, "message": message,
                "errors": [{"domain": "global", "reason": reason, "message": message}],
            }}),
        ),
    }
}
