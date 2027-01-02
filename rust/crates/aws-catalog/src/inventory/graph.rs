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
