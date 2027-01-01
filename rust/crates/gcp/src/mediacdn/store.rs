//! The state of the resources. A resource that another one names cannot be
//! deleted. The number of a resource is never used again, so a new service does
//! not get the cached answers of a deleted one.
use super::TOOLS;
use super::fields::{self, WHY};
use crate::front::{Fault, Result, exhausted, exists, missing, one, precondition, wrong};
use crate::rest::go_json;
use crate::{PROJECT, message, moment};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rusqlite::{OptionalExtension, Row, Transaction, params};
use serde::de::DeserializeOwned;
use serde_json::{Map, Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::mediacdn::check::{Check, Reference, is_id};
use tenka_sim_rules::gcp::mediacdn::{KEYSETS, Kind, ORIGINS, SERVICES, clip, model::Resource};

type Members = Map<String, Value>;

const TYPE: &str = "type.googleapis.com/google.cloud.networkservices.v1.";
/// What only the simulator sets.
const OUTPUT: [&str; 3] = ["name", "createTime", "updateTime"];

pub fn parent() -> String {
    format!("projects/{PROJECT}/locations/global")
}

fn name(kind: &Kind, id: &str) -> String {
    format!("{}/{}/{id}", parent(), kind.collection)
}

fn absent(kind: &Kind) -> Fault {
    missing(format!(
        "The project has none of the {} with this name.",
        kind.collection
    ))
}

struct Stored {
    seq: i64,
    id: String,
    spec: String,
    created: String,
    updated: String,
}

fn stored(row: &Row<'_>) -> rusqlite::Result<Stored> {
    Ok(Stored {
        seq: row.get(0)?,
        id: row.get(1)?,
        spec: row.get(2)?,
        created: row.get(3)?,
        updated: row.get(4)?,
    })
}

impl Stored {
    fn members(&self) -> Result<Members> {
        Ok(serde_json::from_str(&self.spec)?)
    }
}

fn shown(kind: &Kind, id: &str, mut members: Members, created: &str, updated: &str) -> Value {
    for (member, text) in OUTPUT.iter().zip([&*name(kind, id), created, updated]) {
        members.insert((*member).into(), text.into());
    }
    members.into()
}

fn find(tx: &Transaction<'_>, kind: &Kind, id: &str) -> Result<Stored> {
    tx.query_row(
        "SELECT seq, id, spec, created, updated FROM gcp_edge_resources WHERE project=? AND kind=? AND id=?",
        [PROJECT.get(), kind.collection, id],
        stored,
    )
    .optional()?
    .ok_or_else(|| absent(kind))
}

/// The number of a resource and the resource.
pub fn read<T: DeserializeOwned>(tx: &Transaction<'_>, kind: &Kind, id: &str) -> Result<(i64, T)> {
    let row = find(tx, kind, id)?;
    Ok((row.seq, serde_json::from_str(&row.spec)?))
}

pub fn get(tx: &Transaction<'_>, kind: &Kind, id: &str) -> Result<Value> {
    let row = find(tx, kind, id)?;
    let members = row.members()?;
    Ok(shown(kind, &row.id, members, &row.created, &row.updated))
}

/// The members that a request body sets. A name must be the one of the path.
fn decode(kind: &Kind, id: &str, body: &[u8]) -> Result<Members> {
    let fields = match kind.collection {
        "edgeCacheServices" => fields::SERVICE,
        "edgeCacheOrigins" => fields::ORIGIN,
        _ => fields::KEYSET,
    };
    let mut members = object(kind.message, body, fields)?;
    let given = members.get("name").and_then(Value::as_str).unwrap_or("");
    if !given.is_empty() && given != id && given != name(kind, id) {
        return Err(wrong(
            "name must be the name of the resource of the request.",
        ));
    }
    members.retain(|member, _| !OUTPUT.contains(&member.as_str()));
    Ok(members)
}

/// The members of a body, which must not be empty.
pub fn object(message: &str, body: &[u8], fields: message::Fields) -> Result<Members> {
    if body.is_empty() {
        return Err(wrong(format!(
            "The request body must be one JSON object, the {message}."
        )));
    }
    Ok(message::decode(body, message, WHY, fields)?)
}

/// A validated resource.
struct Settled {
    spec: String,
    members: Members,
    named: Vec<Reference>,
}

fn settle(kind: &Kind, id: &str, members: Members) -> Result<Settled> {
    let given = Value::Object(members);
    let resource = match kind.collection {
        "edgeCacheServices" => Resource::Service(serde_json::from_value(given)?),
        "edgeCacheOrigins" => Resource::Origin(serde_json::from_value(given)?),
        _ => Resource::Keyset(serde_json::from_value(given)?),
    };
    let check = Check {
        project: PROJECT.get(),
        tools: &TOOLS,
    };
    let named = check.resource(&resource, id).map_err(wrong)?;
    let spec = go_json(&resource)?;
    Ok(Settled {
        members: serde_json::from_str(&spec)?,
        spec,
        named,
    })
}

/// Replaces the references of a resource. What it names must exist.
fn link(tx: &Transaction<'_>, holder: i64, named: &[Reference]) -> Result<()> {
    tx.execute("DELETE FROM gcp_edge_references WHERE holder=?", [holder])?;
    for Reference { kind, id } in named {
        let target: Option<i64> = tx
            .query_row(
                "SELECT seq FROM gcp_edge_resources WHERE project=? AND kind=? AND id=?",
                [PROJECT.get(), kind.collection, id],
                |r| r.get(0),
            )
            .optional()?;
        let Some(target) = target else {
            return Err(missing(format!(
                "The resource names {}/{id}, which does not exist.",
                kind.collection
            )));
        };
        tx.execute(
            "INSERT INTO gcp_edge_references(holder, target) VALUES(?,?) ON CONFLICT DO NOTHING",
            [holder, target],
        )?;
    }
    Ok(())
}

pub fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}

/// Records and returns the finished operation of a change.
fn finish(
    tx: &Transaction<'_>,
    host: &dyn Host,
    (kind, id): (&Kind, &str),
    verb: &str,
    now: &str,
    result: Option<Value>,
) -> Result<Value> {
    let mut unique = [0; 16];
    host.random(&mut unique)?;
    let reply = match result {
        Some(mut reply) => {
            reply["@type"] = format!("{TYPE}{}", kind.message).into();
            reply
        }
        None => json!({"@type": "type.googleapis.com/google.protobuf.Empty"}),
    };
    let (parent, target) = (parent(), name(kind, id));
    let operation = format!("{parent}/operations/operation-{}", hex(&unique));
    let document = json!({"name": operation, "done": true, "response": reply,
        "metadata": {"@type": format!("{TYPE}OperationMetadata"), "createTime": now, "endTime": now,
            "target": target, "verb": verb, "apiVersion": "v1"}});
    crate::catalog::record_operation(tx, "networkservices", &operation, &parent, &document)?;
    Ok(document)
}

fn now(host: &dyn Host) -> String {
    moment::shortest(host.unix_nanos())
}

pub fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    kind: &Kind,
    id: &str,
    body: &[u8],
) -> Result<Value> {
    if !is_id(id) {
        return Err(wrong(format!(
            "{}Id must have 1 to 64 letters, digits, underscores and hyphens and begin with a letter.",
            kind.one
        )));
    }
    let next = settle(kind, id, decode(kind, id, body)?)?;
    let (count, taken): (i64, bool) = tx.query_row(
        "SELECT count(*), coalesce(sum(id=?), 0) FROM gcp_edge_resources WHERE project=? AND kind=?",
        [id, PROJECT.get(), kind.collection],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if taken {
        let name = name(kind, id);
        return Err(exists(format!("The resource {name} already exists.")));
    }
    if count >= kind.quota {
        return Err(exhausted(format!(
            "A project has at most {} {}.",
            kind.quota, kind.collection
        )));
    }
    let now = now(host);
    let seq = tx.query_row(
        "INSERT INTO gcp_edge_resources(project, kind, id, spec, created, updated) VALUES(?,?,?,?,?,?) RETURNING seq",
        [PROJECT.get(), kind.collection, id, &next.spec, &now, &now],
        |r| r.get(0),
    )?;
    link(tx, seq, &next.named)?;
    let result = shown(kind, id, next.members, &now, &now);
    finish(tx, host, (kind, id), "create", &now, Some(result))
}

/// Replaces the fields that the mask names, or every field without one.
pub fn patch(
    tx: &Transaction<'_>,
    host: &dyn Host,
    kind: &Kind,
    id: &str,
    mask: &str,
    body: &[u8],
) -> Result<Value> {
    let mut given = decode(kind, id, body)?;
    let row = find(tx, kind, id)?;
    let mut members = row.members()?;
    if matches!(mask, "" | "*") {
        members = given;
    } else {
        for field in mask.split(',') {
            if !kind.fields.contains(&field) {
                return Err(wrong(format!(
                    "updateMask: {} is not a field of the resource that the simulator can change. It takes only fields of the first level.",
                    clip(field)
                )));
            }
            match given.get_mut(field) {
                Some(value) => members.insert(field.into(), value.clone()),
                None => members.remove(field),
            };
        }
    }
    let next = settle(kind, id, members)?;
    let now = now(host);
    one(tx.execute(
        "UPDATE gcp_edge_resources SET spec=?, updated=? WHERE seq=?",
        params![next.spec, now, row.seq],
    )?)?;
    link(tx, row.seq, &next.named)?;
    let result = shown(kind, id, next.members, &row.created, &now);
    finish(tx, host, (kind, id), "update", &now, Some(result))
}

pub fn delete(tx: &Transaction<'_>, host: &dyn Host, kind: &Kind, id: &str) -> Result<Value> {
    let seq = find(tx, kind, id)?.seq;
    let holder: Option<String> = tx
        .query_row(
            "SELECT r.kind||'/'||r.id FROM gcp_edge_references l JOIN gcp_edge_resources r ON r.seq=l.holder WHERE l.target=? ORDER BY r.seq LIMIT 1",
            [seq],
            |r| r.get(0),
        )
        .optional()?;
    if let Some(holder) = holder {
        return Err(precondition(format!(
            "The resource is in use by {}/{holder}.",
            parent()
        )));
    }
    one(tx.execute("DELETE FROM gcp_edge_resources WHERE seq=?", [seq])?)?;
    if *kind == SERVICES {
        super::cache::forget(tx, seq)?;
    }
    finish(tx, host, (kind, id), "delete", &now(host), None)
}

const MOST_LISTED: i64 = 100;

/// One page, the oldest resource first. Its token is the position of the last
/// resource, after the collection that it belongs to.
pub fn list(tx: &Transaction<'_>, kind: &Kind, size: &str, token: &str) -> Result<Value> {
    let mut most = MOST_LISTED;
    if !size.is_empty() {
        let given = size.parse::<i32>().ok().filter(|n| *n >= 0);
        let given = given.ok_or_else(|| wrong("pageSize must not be negative."))?;
        if given > 0 {
            most = i64::from(given).min(MOST_LISTED);
        }
    }
    let scope = format!("{}/{}:", parent(), kind.collection);
    let mut after = 0;
    if !token.is_empty() {
        after = super::base64url(token)
            .and_then(|raw| String::from_utf8(raw).ok())
            .and_then(|text| text.strip_prefix(&scope)?.parse::<i64>().ok())
            .ok_or_else(|| wrong("pageToken is not a token of this list."))?;
    }
    let mut rows = tx
        .prepare("SELECT seq, id, spec, created, updated FROM gcp_edge_resources WHERE project=? AND kind=? AND seq>? ORDER BY seq LIMIT ?")?
        .query_map(params![PROJECT.get(), kind.collection, after, most + 1], stored)?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut reply = Map::new();
    if rows.len() as i64 > most {
        rows.truncate(most as usize);
        let last = rows.last().map_or(0, |row| row.seq);
        let token = URL_SAFE_NO_PAD.encode(format!("{scope}{last}"));
        reply.insert("nextPageToken".into(), token.into());
    }
    let items = rows
        .iter()
        .map(|row| {
            Ok(shown(
                kind,
                &row.id,
                row.members()?,
                &row.created,
                &row.updated,
            ))
        })
        .collect::<Result<Vec<_>>>()?;
    reply.insert(kind.collection.into(), items.into());
    Ok(reply.into())
}

pub static KINDS: [&Kind; 3] = [&SERVICES, &ORIGINS, &KEYSETS];
