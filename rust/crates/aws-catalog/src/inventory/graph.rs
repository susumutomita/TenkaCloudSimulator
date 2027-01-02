//! Read only the graph and snapshot headers, without fetching the graph data.
use super::*;

pub(super) fn read(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let call = q.call;
    let snapshot = matches!(call.name, "ListGraphSnapshots" | "GetGraphSnapshot");
    let kind = if snapshot { "graph-snapshot" } else { "graph" };
    let id = match call.name {
        "GetGraph" => Some(text(q.input, "graphIdentifier")),
        "GetGraphSnapshot" => Some(text(q.input, "snapshotIdentifier")),
        _ => None,
    };
    let prefix = format!(
        "arn:aws:neptune-graph:{}:{}:{kind}/",
        call.region, q.env.account
    );
    q.auth
        .authorize(&format!("{prefix}{}", id.unwrap_or("*")))?;
    let scope = if snapshot {
        text(q.input, "graphIdentifier")
    } else {
        ""
    };
    let after = match q.input.get("nextToken") {
        Some(Raw::String(token)) => page::page_after(token, call.name, &call.region, scope)
            .ok_or_else(|| {
                let mut err = attach::fault(
                    "validation",
                    "ValidationException",
                    "The nextToken is not valid for this request.",
                );
                err.fields
                    .insert("reason".into(), Raw::String("ILLEGAL_ARGUMENT".into()));
                err
            })?,
        _ => 0,
    };
    let size = limit(input, 10);
    let sql = if snapshot {
        "SELECT seq,id,name,status,changed_ms,created_ms,source_graph FROM aws_ng_snapshots
         WHERE region=?1 AND (?2 IS NULL OR id=?2) AND (?3='' OR source_graph=?3)
         AND (?2 IS NOT NULL OR seq>?4) ORDER BY seq LIMIT ?5"
    } else {
        "SELECT seq,id,name,status,changed_ms,created_ms,memory,public,replicas,protection,dimension,source_snapshot
         FROM aws_ng_graphs WHERE region=?1 AND (?2 IS NULL OR id=?2)
         AND (?2 IS NOT NULL OR seq>?4) ORDER BY seq LIMIT ?5"
    };
    let mut stmt = q.db.prepare(sql)?;
    let mut rows = stmt.query(rusqlite::params![
        call.region,
        id,
        scope,
        after,
        size as i64 + 1
    ])?;
    let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000);
    let mut items = Vec::new();
    let mut last = 0;
    let mut out = json!({});
    while let Some(r) = rows.next()? {
        if items.len() == size {
            out["nextToken"] = json!(page::page_token(call.name, &call.region, scope, last));
            break;
        }
        last = r.get(0)?;
        let stored_id: String = r.get(1)?;
        let status: String = r.get(3)?;
        let settled = now - i128::from(r.get::<_, i64>(4)?) >= 2000;
        let status = match (settled, status.as_str()) {
            (true, "CREATING" | "UPDATING" | "RESETTING" | "SNAPSHOTTING" | "STARTING") => {
                "AVAILABLE"
            }
            (true, "STOPPING") => "STOPPED",
            (_, s) => s,
        };
        let mut doc = json!({
            "id": stored_id, "name": r.get::<_, String>(2)?,
            "arn": format!("{prefix}{stored_id}"), "status": status
        });
        let created = timestamp(r.get(5)?)?;
        if snapshot {
            doc["sourceGraphId"] = json!(r.get::<_, String>(6)?);
            doc["snapshotCreateTime"] = json!(created);
        } else {
            doc["createTime"] = json!(created);
            doc["provisionedMemory"] = json!(r.get::<_, i64>(6)?);
            doc["publicConnectivity"] = json!(r.get::<_, bool>(7)?);
            doc["replicaCount"] = json!(r.get::<_, i64>(8)?);
            doc["deletionProtection"] = json!(r.get::<_, bool>(9)?);
            if let Some(dim) = r.get::<_, Option<i64>>(10)? {
                doc["vectorSearchConfiguration"] = json!({"dimension":dim});
            }
            if let Some(source) = r.get::<_, Option<String>>(11)? {
                doc["sourceSnapshotId"] = json!(source);
            }
        }
        if id.is_some() {
            return attach::reply(q, &doc);
        }
        items.push(doc);
    }
    if let Some(id) = id {
        let subject = if snapshot { "graph snapshot" } else { "graph" };
        return Err(attach::missing(format!("The {subject} {id} does not exist.")).into());
    }
    out[if snapshot { "graphSnapshots" } else { "graphs" }] = Value::Array(items);
    attach::reply(q, &out)
}

fn constraint(message: impl Into<String>) -> Failure {
    let mut err = attach::fault("validation", "ValidationException", message);
    err.fields
        .insert("reason".into(), Raw::String("CONSTRAINT_VIOLATION".into()));
    err
}
pub(super) fn tags(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    use rusqlite::OptionalExtension;
    use std::collections::BTreeMap;
    let arn = text(q.input, "resourceArn");
    let mut added = BTreeMap::new();
    if let Some(Raw::Object(tags)) = q.input.get("tags") {
        static KEY: std::sync::LazyLock<regex::Regex> =
            std::sync::LazyLock::new(|| regex::Regex::new(r"^[a-zA-Z+-=._:/]+$").unwrap());
        for (key, val) in tags {
            if key.starts_with("aws:") || !KEY.is_match(key) {
                return Err(constraint(format!(
                    "Tag key {key:?} must match [a-zA-Z+-=._:/]+ and not start with aws:."
                ))
                .into());
            }
            let Raw::String(val) = val else {
                return Err(attach::internal().into());
            };
            if val.contains('\0') {
                return Err(constraint("Tag values cannot contain NUL.").into());
            }
            added.insert(key.clone(), val.clone());
        }
    }
    q.auth.authorize(arn)?;
    let prefix = format!("arn:aws:neptune-graph:{}:{}:", q.call.region, q.env.account);
    let valid = |id: &str, start: &str| {
        id.strip_prefix(start).is_some_and(|v| {
            v.len() == 10
                && v.bytes()
                    .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit())
        })
    };
    let (table, id) = match arn.strip_prefix(&prefix).and_then(|s| s.split_once('/')) {
        Some(("graph", id)) if valid(id, "g-") => ("aws_ng_graphs", id),
        Some(("graph-snapshot", id)) if valid(id, "gs-") => ("aws_ng_snapshots", id),
        _ => {
            return Err(attach::missing(format!(
                "No Neptune Analytics graph or graph snapshot has the ARN {arn} in this Region."
            ))
            .into());
        }
    };
    let db = crate::mutation::begin(q.call.request, q.db)?;
    let raw: String = db
        .query_row(
            &format!("SELECT tags FROM {table} WHERE region=? AND id=?"),
            [q.call.region.as_str(), id],
            |r| r.get(0),
        )
        .optional()?
        .ok_or_else(|| attach::missing(format!("The resource {arn} does not exist.")))?;
    let mut tags: BTreeMap<String, String> =
        serde_json::from_str(&raw).map_err(|_| attach::internal())?;
    if q.call.name == "ListTagsForResource" {
        return attach::reply(q, &json!({"tags":tags}));
    }
    tags.extend(added);
    if let Some(Raw::Array(keys)) = q.input.get("tagKeys") {
        for key in keys {
            let Raw::String(k) = key else {
                return Err(attach::internal().into());
            };
            tags.remove(k);
        }
    }
    if tags.len() > 50 {
        return Err(constraint("A resource holds at most 50 tags.").into());
    }
    db.execute(
        &format!("UPDATE {table} SET tags=? WHERE region=? AND id=?"),
        rusqlite::params![json!(tags).to_string(), q.call.region, id],
    )?;
    crate::mutation::commit(q.call.request, db)?;
    Ok(Fields::new())
}
