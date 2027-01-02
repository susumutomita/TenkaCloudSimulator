//! Local graph headers and snapshots. SQL copies stored data without executing queries.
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
        let doc = header(r, snapshot, &prefix, now)?;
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
    let added = input_tags(q)?;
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

fn header(r: &rusqlite::Row, snapshot: bool, prefix: &str, now: i128) -> Result<Value> {
    let stored_id: String = r.get(1)?;
    let status: String = r.get(3)?;
    let settled = now - i128::from(r.get::<_, i64>(4)?) >= 2000;
    let status = match (settled, status.as_str()) {
        (true, "CREATING" | "UPDATING" | "RESETTING" | "SNAPSHOTTING" | "STARTING") => "AVAILABLE",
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
    Ok(doc)
}

fn input_tags(q: &Lookup) -> Result<std::collections::BTreeMap<String, String>> {
    use std::collections::BTreeMap;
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
    Ok(added)
}

fn conflict(message: String) -> Failure {
    attach::fault("conflict", "ConflictException", message)
}

fn prefix(q: &Lookup, snapshot: bool) -> String {
    let kind = if snapshot { "graph-snapshot" } else { "graph" };
    format!(
        "arn:aws:neptune-graph:{}:{}:{kind}/",
        q.call.region, q.env.account
    )
}

// This reads the same columns as the two inventory queries, inside the
// mutation transaction. No graph contents enter the API response.
fn saved(
    q: &Lookup,
    tx: &rusqlite::Transaction,
    snapshot: bool,
    id: &str,
    now: i64,
) -> Result<Value> {
    let sql = if snapshot {
        "SELECT seq,id,name,status,changed_ms,created_ms,source_graph FROM aws_ng_snapshots
 WHERE region=? AND id=?"
    } else {
        "SELECT seq,id,name,status,changed_ms,created_ms,memory,public,replicas,protection,dimension,source_snapshot
 FROM aws_ng_graphs WHERE region=? AND id=?"
    };
    let mut stmt = tx.prepare(sql)?;
    let mut rows = stmt.query([q.call.region.as_str(), id])?;
    let what = if snapshot { "graph snapshot" } else { "graph" };
    let row = rows
        .next()?
        .ok_or_else(|| attach::missing(format!("The {what} {id} does not exist.")))?;
    header(row, snapshot, &prefix(q, snapshot), i128::from(now))
}

pub(super) fn change(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let op = q.call.name;
    if input.contains_key("publicConnectivity")
        || input.contains_key("kmsKeyIdentifier")
        || op == "DeleteGraph" && !matches!(input.get("skipSnapshot"), Some(Canonical::Bool(true)))
    {
        return Err(attach::fault("unimplemented","","Only local graph metadata without connectivity, key settings or automatic final snapshots is supported.").into());
    }
    let now = i64::try_from(q.env.now.unix_timestamp_nanos().div_euclid(1_000_000))
        .map_err(|_| attach::internal())?;
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    let doc = match op {
        "CreateGraph" | "CreateGraphSnapshot" | "RestoreGraphFromSnapshot" => {
            create(q, input, &tx, now)?
        }
        "UpdateGraph" | "DeleteGraph" | "DeleteGraphSnapshot" => modify(q, input, &tx, now)?,
        _ => return Err(attach::internal().into()),
    };
    let result = attach::reply(q, &doc)?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(result)
}

fn integer(input: &Input, key: &str) -> Option<i64> {
    if let Some(Canonical::Integer(v)) = input.get(key) {
        Some(*v)
    } else {
        None
    }
}

fn create(q: &mut Lookup, input: &Input, tx: &rusqlite::Transaction, now: i64) -> Result<Value> {
    use crate::store::write;
    let op = q.call.name;
    let snapshot = op == "CreateGraphSnapshot";
    let restore = op == "RestoreGraphFromSnapshot";
    let (field, reserved) = if snapshot {
        ("snapshotName", "gs-")
    } else {
        ("graphName", "g-")
    };
    let name = text(q.input, field);
    static NAME: std::sync::LazyLock<regex::Regex> =
        std::sync::LazyLock::new(|| regex::Regex::new(r"^[a-z][a-z0-9]*(-[a-z0-9]+)*$").unwrap());
    if name.starts_with(reserved) || !NAME.is_match(name) {
        return Err(constraint(format!("{field} must be 1 to 63 lowercase letters, digits or single hyphens, start with a letter, not end with a hyphen and not start with {reserved}.")).into());
    }
    let labels = input_tags(q)?;
    let suffix = crate::generate::Generator::parse("alnum:10")
        .and_then(|g| g.issue("", q.env.entropy))
        .map_err(|_| attach::internal())?;
    let id = format!("{reserved}{suffix}");
    let arn = format!("{}{id}", prefix(q, snapshot));
    let source = text(
        q.input,
        if snapshot {
            "graphIdentifier"
        } else {
            "snapshotIdentifier"
        },
    );
    if snapshot || restore {
        q.auth
            .authorize(&format!("{}{source}", prefix(q, restore)))?;
    }
    q.auth.authorize(&arn)?;
    if !labels.is_empty() {
        q.auth.action("neptune-graph:TagResource", &arn)?
    }
    if snapshot || restore {
        let from = saved(q, tx, restore, source, now)?;
        if from["status"] != "AVAILABLE" {
            let (subject, action) = if snapshot {
                ("graph", "snapshot")
            } else {
                ("graph snapshot", "restore")
            };
            let state = from["status"].as_str().ok_or_else(attach::internal)?;
            return Err(conflict(format!(
                "The {subject} {source} is {state}; a {action} needs it to be AVAILABLE."
            ))
            .into());
        }
    }
    let (table, kind, quota) = if snapshot {
        ("aws_ng_snapshots", "graph snapshot", 50)
    } else {
        ("aws_ng_graphs", "graph", 10)
    };
    let region = &q.call.region;
    let (count, duplicate) = tx.query_row(
        &format!("SELECT count(*),count(*) FILTER(WHERE name=?) FROM {table} WHERE region=?"),
        [name, region],
        |row| Ok((row.get::<_, i64>(0)?, row.get::<_, i64>(1)?)),
    )?;
    if count >= quota {
        return Err(attach::fault(
            "limit",
            "",
            format!(
                "At most {quota} {kind}s exist per Region (the default Neptune Analytics quota)."
            ),
        )
        .into());
    }
    if duplicate > 0 {
        return Err(conflict(format!(
            "A {kind} named {name} already exists in this Region."
        ))
        .into());
    }
    let seq = write::next_seq(tx)?;
    let tags = json!(labels).to_string();
    let memory = integer(input, "provisionedMemory");
    let replicas = integer(input, "replicaCount").unwrap_or(1);
    let protection = !matches!(
        input.get("deletionProtection"),
        Some(Canonical::Bool(false))
    );
    if snapshot {
        write::exactly_one(tx.execute(
 "INSERT INTO aws_ng_snapshots(region,id,seq,name,source_graph,status,changed_ms,memory,dimension,tags,created_ms,data)
 SELECT region,?1,?2,?3,id,'CREATING',?4,memory,dimension,?5,?4,data
 FROM aws_ng_graphs WHERE region=?6 AND id=?7",
 rusqlite::params![id,seq,name,now,tags,region,source]))?;
        write::exactly_one(tx.execute(
            "UPDATE aws_ng_graphs SET status='SNAPSHOTTING',changed_ms=? WHERE region=? AND id=?",
            rusqlite::params![now, region, source],
        ))?;
    } else if restore {
        write::exactly_one(tx.execute(
 "INSERT INTO aws_ng_graphs(region,id,seq,name,status,changed_ms,memory,public,replicas,dimension,protection,source_snapshot,tags,created_ms,data)
 SELECT region,?1,?2,?3,'CREATING',?4,coalesce(?5,memory),0,?6,dimension,?7,id,?8,?4,data
 FROM aws_ng_snapshots WHERE region=?9 AND id=?10",
 rusqlite::params![id,seq,name,now,memory,replicas,protection,tags,region,source]))?;
    } else {
        let dimension = match input.get("vectorSearchConfiguration") {
            Some(Canonical::Object(v)) => integer(v, "dimension"),
            _ => None,
        };
        write::exactly_one(tx.execute(
 "INSERT INTO aws_ng_graphs(region,id,seq,name,status,changed_ms,memory,public,replicas,dimension,protection,tags,created_ms,data)
 VALUES(?1,?2,?3,?4,'CREATING',?5,?6,0,?7,?8,?9,?10,?5,?11)",
 rusqlite::params![region,id,seq,name,now,memory,replicas,dimension,protection,tags,r#"{"nodes":[],"edges":[]}"#]))?;
    }
    saved(q, tx, snapshot, &id, now)
}

fn modify(q: &mut Lookup, input: &Input, tx: &rusqlite::Transaction, now: i64) -> Result<Value> {
    use crate::store::write;
    let op = q.call.name;
    let snapshot = op == "DeleteGraphSnapshot";
    let id = text(
        q.input,
        if snapshot {
            "snapshotIdentifier"
        } else {
            "graphIdentifier"
        },
    );
    q.auth.authorize(&format!("{}{id}", prefix(q, snapshot)))?;
    let mut doc = saved(q, tx, snapshot, id, now)?;
    let state = doc["status"].as_str().ok_or_else(attach::internal)?;
    let region = &q.call.region;
    if snapshot {
        if state != "AVAILABLE" {
            return Err(conflict(format!(
                "The graph snapshot {id} is {state}; it can be deleted once it is AVAILABLE."
            ))
            .into());
        }
        write::exactly_one(tx.execute(
            "DELETE FROM aws_ng_snapshots WHERE region=? AND id=?",
            [region.as_str(), id],
        ))?;
    } else {
        let delete = op == "DeleteGraph";
        if !(state == "AVAILABLE" || delete && state == "STOPPED") {
            let allowed = if delete {
                "AVAILABLE or STOPPED"
            } else {
                "AVAILABLE"
            };
            return Err(conflict(format!(
                "The graph {id} is {state}; {op} needs it to be {allowed}."
            ))
            .into());
        }
        if !delete {
            let old = doc["provisionedMemory"]
                .as_i64()
                .ok_or_else(attach::internal)?;
            let memory = integer(input, "provisionedMemory").unwrap_or(old);
            let protect = match input.get("deletionProtection") {
                Some(Canonical::Bool(v)) => *v,
                _ => doc["deletionProtection"] == true,
            };
            let next = if memory != old {
                "UPDATING"
            } else {
                "AVAILABLE"
            };
            write::exactly_one(tx.execute(
 "UPDATE aws_ng_graphs SET status=?,changed_ms=CASE WHEN memory<>? THEN ? ELSE changed_ms END,memory=?,protection=? WHERE region=? AND id=?",
 rusqlite::params![next,memory,now,memory,protect,region,id]))?;
            return saved(q, tx, false, id, now);
        }
        if doc["deletionProtection"] == true {
            return Err(constraint(format!(
                "The graph {id} has deletion protection enabled and cannot be deleted."
            ))
            .into());
        }
        write::exactly_one(tx.execute(
            "DELETE FROM aws_ng_graphs WHERE region=? AND id=?",
            [region.as_str(), id],
        ))?;
    }
    doc["status"] = json!("DELETING");
    Ok(doc)
}

pub(super) fn summary(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let id = text(q.input, "graphIdentifier");
    q.auth.authorize(&format!("{}{id}", prefix(q, false)))?;
    let tx = q.db.unchecked_transaction()?;
    let now = i64::try_from(q.env.now.unix_timestamp_nanos().div_euclid(1_000_000))
        .map_err(|_| attach::internal())?;
    let doc = saved(q, &tx, false, id, now)?;
    let state = doc["status"].as_str().ok_or_else(attach::internal)?;
    if !matches!(state, "AVAILABLE" | "SNAPSHOTTING") {
        let mut err = attach::fault(
            "validation",
            "ValidationException",
            format!(
                "The graph {id} is {state}; a summary is computed only while it is AVAILABLE or SNAPSHOTTING."
            ),
        );
        err.fields
            .insert("reason".into(), Raw::String("BAD_REQUEST".into()));
        return Err(err.into());
    }
    let data: String = tx.query_row(
        "SELECT data FROM aws_ng_graphs WHERE region=? AND id=?",
        [q.call.region.as_str(), id],
        |r| r.get(0),
    )?;
    let value: Value = if data.is_empty() {
        json!({})
    } else {
        serde_json::from_str(&data).map_err(|_| attach::internal())?
    };
    let summary = statistics(&value, text(q.input, "mode") == "DETAILED")?;
    attach::reply(
        q,
        &json!({"version":"v1","lastStatisticsComputationTime":stamp::format(q.env.now),"graphSummary":summary}),
    )
}

mod stats {
    use super::*;
    use std::collections::{BTreeMap, BTreeSet};
    #[derive(Default)]
    pub(super) struct Properties {
        pub labels: BTreeSet<String>,
        pub counts: BTreeMap<String, usize>,
        pub values: usize,
        // Keep the encounter order so that equally frequent shapes remain stable.
        shapes: Vec<(Vec<String>, Vec<String>, usize)>,
        index: BTreeMap<(Vec<String>, Vec<String>), usize>,
    }
    impl Properties {
        pub fn record(&mut self, item: &Value, outgoing: Vec<String>) -> Result<()> {
            let mut keys = Vec::new();
            if !item["props"].is_null() {
                for k in item["props"]
                    .as_object()
                    .ok_or_else(attach::internal)?
                    .keys()
                {
                    *self.counts.entry(k.clone()).or_default() += 1;
                    self.values += 1;
                    keys.push(k.clone());
                }
            }
            keys.sort();
            let slot = self
                .index
                .entry((keys.clone(), outgoing.clone()))
                .or_insert_with(|| {
                    self.shapes.push((keys, outgoing, 0));
                    self.shapes.len() - 1
                });
            self.shapes[*slot].2 += 1;
            Ok(())
        }
        pub fn properties(&self) -> Vec<Value> {
            let mut entries = self.counts.iter().collect::<Vec<_>>();
            entries.sort_by_key(|(_, count)| std::cmp::Reverse(**count));
            entries
                .into_iter()
                .map(|(name, n)| json!({(name):n}))
                .collect()
        }
        pub fn structures(mut self, node: bool) -> Value {
            self.shapes.sort_by_key(|(_, _, n)| std::cmp::Reverse(*n));
            Value::Array(self.shapes.into_iter().map(|(props,labels,count)|if node{
        json!({"count":count,"nodeProperties":props,"distinctOutgoingEdgeLabels":labels})
      }else{json!({"count":count,"edgeProperties":props})}).collect())
        }
    }
}

fn statistics(data: &Value, detailed: bool) -> Result<Value> {
    use std::collections::{BTreeMap, BTreeSet};
    fn members(v: &Value) -> Result<&[Value]> {
        if v.is_null() {
            return Ok(&[]);
        }
        Ok(v.as_array().ok_or_else(attach::internal)?)
    }
    fn key(v: &Value) -> Result<&str> {
        Ok(v.as_str()
            .filter(|s| !s.is_empty())
            .ok_or_else(attach::internal)?)
    }
    if !data.is_object() {
        return Err(attach::internal().into());
    }
    let nodes = members(&data["nodes"])?;
    let edges = members(&data["edges"])?;
    let mut outgoing = BTreeMap::new();
    let mut n = stats::Properties::default();
    let mut e = stats::Properties::default();
    for node in nodes {
        if outgoing
            .insert(key(&node["id"])?, BTreeSet::new())
            .is_some()
        {
            return Err(attach::internal().into());
        }
        for label in members(&node["labels"])? {
            n.labels.insert(key(label)?.to_owned());
        }
    }
    for edge in edges {
        key(&edge["id"])?;
        let label = key(&edge["type"])?;
        if !outgoing.contains_key(key(&edge["end"])?) {
            return Err(attach::internal().into());
        }
        outgoing
            .get_mut(key(&edge["start"])?)
            .ok_or_else(attach::internal)?
            .insert(label.to_owned());
        e.labels.insert(label.to_owned());
        e.record(edge, vec![])?;
    }
    for node in nodes {
        let labels = outgoing
            .remove(key(&node["id"])?)
            .ok_or_else(attach::internal)?;
        n.record(node, labels.into_iter().collect())?;
    }
    let mut result = json!({
    "numNodes":nodes.len(),"numEdges":edges.len(),"numNodeLabels":n.labels.len(),"numEdgeLabels":e.labels.len(),
    "nodeLabels":n.labels,"edgeLabels":e.labels,"numNodeProperties":n.counts.len(),"numEdgeProperties":e.counts.len(),
    "nodeProperties":n.properties(),"edgeProperties":e.properties(),"totalNodePropertyValues":n.values,"totalEdgePropertyValues":e.values
    });
    if detailed {
        result["nodeStructures"] = n.structures(true);
        result["edgeStructures"] = e.structures(false);
    }
    Ok(result)
}
