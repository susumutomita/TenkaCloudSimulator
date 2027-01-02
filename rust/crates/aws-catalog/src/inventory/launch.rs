//! Launch Wizard deployment summaries, independent of the optional workload catalog.
use super::*;

pub(super) fn list(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let mut filters = Vec::new();
    if let Some(Raw::Array(items)) = q.input.get("filters") {
        for item in items {
            let Raw::Object(f) = item else {
                return Err(crate::authorize::internal().into());
            };
            let key = text(f, "name");
            if key.is_empty() {
                return Err(
                    Failure::from(crate::raw::Fault::invalid("Each filter needs a name.")).into(),
                );
            }
            filters.push((key, f.get("values")));
        }
    }
    q.auth.authorize("*")?;
    let call = q.call;
    let scope = store::fingerprint(input, &["nextToken", "maxResults"]).map_err(Failure::from)?;
    let after = match q.input.get("nextToken") {
        Some(Raw::String(token)) => page::page_after(token, call.name, &call.region, &scope)
            .ok_or_else(|| {
                Failure::from(crate::raw::Fault::invalid(
                    "The next token does not match this request.",
                ))
            })?,
        _ => 0,
    };
    let size = limit(input, 100);
    // Check the stored maps without returning their contents in the summary.
    let mut stmt = q.db.prepare(
        "SELECT seq,id,name,workload,pattern,status,created_ms,
       json_type(specifications)='object' AND json_type(tags)='object'
       AND NOT EXISTS(SELECT 1 FROM json_each(specifications) WHERE type NOT IN ('text','null'))
       AND NOT EXISTS(SELECT 1 FROM json_each(tags) WHERE type NOT IN ('text','null'))
       FROM aws_lw_deployments WHERE region=? ORDER BY seq",
    )?;
    let mut rows = stmt.query([&call.region])?;
    let mut items = Vec::new();
    let mut last = 0;
    let mut out = json!({});
    while let Some(r) = rows.next()? {
        let seq: i64 = r.get(0)?;
        let workload: String = r.get(3)?;
        let status: String = r.get(5)?;
        if !r.get::<_, bool>(7)?
            || !call.service.model().shapes["DeploymentStatus"]
                .choices
                .contains(&status)
        {
            return Err(store::Error::Invalid("invalid stored Launch Wizard deployment").into());
        }
        let matches = filters.iter().all(|(key, values)| {
            let want = if *key == "DEPLOYMENT_STATUS" {
                &status
            } else {
                &workload
            };
            let Some(Raw::Array(list)) = values else {
                return false;
            };
            list.iter()
                .any(|value| matches!(value,Raw::String(s) if s==want))
        });
        if seq <= after || !matches {
            continue;
        }
        if items.len() == size {
            out["nextToken"] = json!(page::page_token(call.name, &call.region, &scope, last));
            continue;
        }
        last = seq;
        items.push(json!({
            "id": r.get::<_, String>(1)?, "name": r.get::<_, String>(2)?,
            "workloadName": workload, "patternName": r.get::<_, String>(4)?,
            "status": status, "createdAt": timestamp(r.get(6)?)?
        }));
    }
    out["deployments"] = Value::Array(items);
    attach::reply(q, &out)
}

fn invalid(message: impl Into<String>) -> crate::references::Error {
    Failure::from(crate::raw::Fault::invalid(message)).into()
}

pub(super) fn deployment(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    use crate::{mutation, store::write};
    use rusqlite::OptionalExtension;
    use std::collections::BTreeMap;
    let prefix = format!(
        "arn:aws:launchwizard:{}:{}:deployment/",
        q.call.region, q.env.account
    );
    let arn = if q.input.contains_key("resourceArn") {
        text(q.input, "resourceArn").to_owned()
    } else {
        format!("{prefix}{}", text(q.input, "deploymentId"))
    };
    let mut add = BTreeMap::new();
    let mut remove = vec![];
    if let Some(Raw::Object(items)) = q.input.get("tags") {
        for (key, value) in items {
            let Raw::String(value) = value else {
                return Err(attach::internal().into());
            };
            add.insert(key.clone(), value.clone());
        }
    }
    if let Some(Raw::Array(keys)) = q.input.get("tagKeys") {
        for key in keys {
            let Raw::String(key) = key else {
                return Err(attach::internal().into());
            };
            remove.push(key);
        }
    }
    for key in add.keys().chain(remove.iter().copied()) {
        static KEY: std::sync::LazyLock<regex::Regex> =
            std::sync::LazyLock::new(|| regex::Regex::new(r"^[a-zA-Z+-=._:/]+$").unwrap());
        if !KEY.is_match(key) {
            return Err(invalid(format!(
                "Tag key {key:?} must match [a-zA-Z+-=._:/]+."
            )));
        }
        if key.starts_with("aws:") {
            return Err(invalid("Tag keys beginning with aws: are reserved."));
        }
    }
    let op = q.call.name;
    q.auth.authorize(if op == "ListDeploymentEvents" {
        "*"
    } else {
        &arn
    })?;
    let id = arn
        .strip_prefix(&prefix)
        .filter(|s| {
            (2..=128).contains(&s.len())
                && s.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
        })
        .ok_or_else(|| {
            attach::fault(
                "notfound",
                "ResourceNotFoundException",
                "The ARN names no Launch Wizard deployment of this account and Region.",
            )
        })?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let (seq, name, workload, pattern, specification, labels, status, created) = tx
        .query_row(
            "SELECT seq,name,workload,pattern,specifications,tags,status,created_ms
 FROM aws_lw_deployments WHERE region=? AND id=?",
            [q.call.region.as_str(), id],
            |r| {
                Ok((
                    r.get::<_, i64>(0)?,
                    r.get::<_, String>(1)?,
                    r.get::<_, String>(2)?,
                    r.get::<_, String>(3)?,
                    r.get::<_, String>(4)?,
                    r.get::<_, String>(5)?,
                    r.get::<_, String>(6)?,
                    r.get::<_, i64>(7)?,
                ))
            },
        )
        .optional()?
        .ok_or_else(|| {
            attach::fault(
                "notfound",
                "ResourceNotFoundException",
                "The deployment does not exist.",
            )
        })?;
    if !q.call.service.model().shapes["DeploymentStatus"]
        .choices
        .contains(&status)
    {
        return Err(store::Error::Invalid("invalid stored Launch Wizard deployment status").into());
    }
    let mut tags: BTreeMap<String, String> =
        serde_json::from_str(&labels).map_err(|_| attach::internal())?;
    let specs: BTreeMap<String, String> =
        serde_json::from_str(&specification).map_err(|_| attach::internal())?;
    let result = match op {
        "GetDeployment" => json!({"deployment":{
        "id":id,"deploymentArn":arn,"name":name,"workloadName":workload,
        "patternName":pattern,"specifications":specs,"tags":tags,"status":status,"createdAt":timestamp(created)?
        }}),
        "ListTagsForResource" => json!({"tags":tags}),
        "ListDeploymentEvents" => events(q, input, &tx, seq, id)?,
        "DeleteDeployment" => {
            write::exactly_one(tx.execute("DELETE FROM aws_lw_deployments WHERE seq=?", [seq]))?;
            json!({"status":"DELETED"})
        }
        "TagResource" | "UntagResource" => {
            tags.extend(add);
            for key in remove {
                tags.remove(key);
            }
            if tags.len() > 200 {
                return Err(invalid("At most 200 tags are supported per deployment."));
            }
            write::exactly_one(tx.execute(
                "UPDATE aws_lw_deployments SET tags=? WHERE seq=?",
                rusqlite::params![json!(tags).to_string(), seq],
            ))?;
            json!({})
        }
        _ => return Err(attach::internal().into()),
    };
    let reply = attach::reply(q, &result)?;
    mutation::commit(q.call.request, tx)?;
    Ok(reply)
}

fn events(
    q: &Lookup,
    input: &Input,
    tx: &rusqlite::Transaction,
    seq: i64,
    id: &str,
) -> Result<Value> {
    let call = q.call;
    let max = limit(input, 100);
    let mut after = match input.get("nextToken") {
        Some(Canonical::String(token)) => page::page_after(token, call.name, &call.region, id)
            .ok_or_else(|| invalid("The next token does not match this request."))?,
        _ => 0,
    };
    let mut stmt = tx.prepare(
        "SELECT seq,name,description,status,reason,at_ms FROM aws_lw_events
 WHERE deployment=? ORDER BY seq",
    )?;
    let mut rows = stmt.query([seq])?;
    let mut out = json!({});
    let mut items = vec![];
    while let Some(row) = rows.next()? {
        let status: String = row.get(3)?;
        if !call.service.model().shapes["EventStatus"]
            .choices
            .contains(&status)
        {
            return Err(store::Error::Invalid("invalid stored Launch Wizard event status").into());
        }
        let current: i64 = row.get(0)?;
        if current <= after {
            continue;
        }
        if items.len() == max {
            out["nextToken"] = json!(page::page_token(call.name, &call.region, id, after));
            continue;
        }
        after = current;
        let mut event = json!({
        "name":row.get::<_,String>(1)?,"description":row.get::<_,String>(2)?,
        "status":status,"timestamp":timestamp(row.get(5)?)?
        });
        let reason: String = row.get(4)?;
        if !reason.is_empty() {
            event["statusReason"] = json!(reason)
        }
        items.push(event);
    }
    out["deploymentEvents"] = Value::Array(items);
    Ok(out)
}
