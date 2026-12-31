use super::*;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rusqlite::{OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use spec::{Input, Operation};

fn document(value: &Value) -> Result<String> {
    // Match Go encoding/json's escaping when enforcing the stored byte budget.
    let s = value
        .to_string()
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029");
    if s.len() > catalog::DOCUMENT_LIMIT {
        return Err(invalid(
            "The resource exceeds the simulator's 64 KiB metadata limit.",
        ));
    }
    Ok(s)
}
fn exactly_one(n: usize) -> Result<()> {
    if n != 1 {
        return Err(Failure(
            409,
            "ABORTED",
            "The resource changed concurrently; read it again before retrying.".into(),
        ));
    }
    Ok(())
}
fn budget(tx: &Transaction<'_>) -> Result<()> {
    let used: i64 = tx.query_row(
        "SELECT coalesce(sum(length(document)),0) FROM gcp_catalog_resources",
        [],
        |r| r.get(0),
    )?;
    if used > catalog::STORAGE_LIMIT {
        return Err(Failure(
            429,
            "RESOURCE_EXHAUSTED",
            "The simulator catalog metadata budget is exhausted.".into(),
        ));
    }
    Ok(())
}

#[derive(Serialize, Deserialize)]
struct Cursor {
    p: String,
    k: String,
    a: i64,
}

fn list(
    tx: &Transaction<'_>,
    op: &Operation<'_>,
    input: Input,
    parent: &str,
    kind: &str,
) -> Result<Value> {
    let size = match input
        .query
        .get("pageSize")
        .map(|s| s.parse::<i32>())
        .transpose()
    {
        Ok(None | Some(0)) => 50,
        Ok(Some(n)) if n > 0 => n.min(1000),
        _ => return Err(invalid("Invalid page size.")),
    };
    let mut after = 0;
    if let Some(token) = input.query.get("pageToken").filter(|t| !t.is_empty()) {
        let cursor: Cursor = URL_SAFE_NO_PAD
            .decode(token)
            .ok()
            .and_then(|v| serde_json::from_slice(&v).ok())
            .ok_or_else(|| invalid("Invalid page token."))?;
        if cursor.p != parent || cursor.k != kind || cursor.a < 0 {
            return Err(invalid("Invalid page token."));
        }
        after = cursor.a;
    }
    let mut stmt=tx.prepare("SELECT seq,document FROM gcp_catalog_resources WHERE api=? AND parent=? AND collection=? AND seq>? ORDER BY seq LIMIT ?")?;
    let mut rows = stmt.query(params![op.api, parent, kind, after, size + 1])?;
    let mut items = Vec::new();
    let mut out = json!({});
    while let Some(row) = rows.next()? {
        if items.len() == size as usize {
            let cursor = Cursor {
                p: parent.into(),
                k: kind.into(),
                a: after,
            };
            out["nextPageToken"] = URL_SAFE_NO_PAD
                .encode(serde_json::to_vec(&cursor).map_err(|_| internal())?)
                .into();
            break;
        }
        after = row.get(0)?;
        let data: String = row.get(1)?;
        items.push(serde_json::from_str(&data).map_err(|_| internal())?);
    }
    out[op.list_key()?] = Value::Array(items);
    Ok(out)
}

pub(super) fn run(
    tx: &Transaction<'_>,
    op: &Operation<'_>,
    input: Input,
    stamp: &str,
) -> Result<Value> {
    let api = op.api;
    let parent = match op.location {
        Some(loc) => format!("projects/{PROJECT}/locations/{loc}"),
        None => format!("projects/{PROJECT}"),
    };
    let c = op.collection;
    let kind = c["ID"].as_str().ok_or_else(internal)?;
    if op.action == Action::List {
        return list(tx, op, input, &parent, kind);
    }
    let mut body = input.body;
    let id = if op.action == Action::Create {
        match c["IDParam"].as_str() {
            Some(param) => input.query.get(param).map(String::as_str),
            None => body["name"].as_str(),
        }
        .filter(|v| catalog::valid_id(api, v))
        .ok_or_else(|| invalid("Invalid resource ID."))?
        .to_owned()
    } else {
        op.id.ok_or_else(unsupported)?.to_owned()
    };
    let name = format!("{parent}/{kind}/{id}");
    let display = if c["ShortName"] == true { &id } else { &name };
    let row:Option<(String,i64)>=tx.query_row("SELECT document,generation FROM gcp_catalog_resources WHERE api=? AND name=? AND collection=? AND parent=? AND id=?",params![api,name,kind,parent,id],|r|Ok((r.get(0)?,r.get(1)?))).optional()?;
    if op.action == Action::Create {
        if row.is_some() {
            return Err(Failure(
                409,
                "ALREADY_EXISTS",
                format!("Resource '{name}' already exists."),
            ));
        }
        let count: i64 = tx.query_row(
            "SELECT count(*) FROM gcp_catalog_resources WHERE api=? AND parent=? AND collection=?",
            params![api, parent, kind],
            |r| r.get(0),
        )?;
        let limit = c["Limit"].as_i64().ok_or_else(unsupported)?;
        if count >= limit {
            return Err(Failure(
                429,
                "RESOURCE_EXHAUSTED",
                format!("The simulator allows at most {limit} {kind} per parent."),
            ));
        }
        body["name"] = display.clone().into();
        body["createTime"] = stamp.into();
        body["updateTime"] = stamp.into();
        let data = document(&body)?;
        let seq: i64 = tx.query_row(
            "UPDATE gcp_catalog_sequence SET next=next+1 WHERE id=1 RETURNING next-1",
            [],
            |r| r.get(0),
        )?;
        exactly_one(tx.execute("INSERT INTO gcp_catalog_resources(api,name,parent,collection,id,document,seq,generation) VALUES(?,?,?,?,?,?,?,1)",params![api,name,parent,kind,id,data,seq])?)?;
        budget(tx)?;
        return Ok(body);
    }
    let (data, generation) = row.ok_or_else(|| {
        Failure(
            404,
            "NOT_FOUND",
            format!("Resource '{name}' was not found."),
        )
    })?;
    let mut saved: Value = serde_json::from_str(&data).map_err(|_| internal())?;
    if !saved.is_object() || saved["name"] != display.as_str() {
        return Err(internal());
    }
    match op.action {
        Action::Get => Ok(saved),
        Action::Patch => {
            let mutable = c["Mutable"].as_array().ok_or_else(unsupported)?;
            let fields: Vec<&str> = match input.query.get("updateMask").map(String::as_str) {
                None | Some("") => body
                    .as_object()
                    .ok_or_else(internal)?
                    .keys()
                    .map(String::as_str)
                    .collect(),
                Some(mask) => mask.split(',').map(str::trim).collect(),
            };
            let obj = saved.as_object_mut().ok_or_else(internal)?;
            for key in fields {
                if key == "name" && body[key] == id {
                    continue;
                }
                if !mutable.iter().any(|v| v == key) {
                    return Err(invalid(&format!(
                        "Field {key:?} cannot be updated by the simulator."
                    )));
                }
                if let Some(v) = body.get(key) {
                    obj.insert(key.into(), v.clone());
                } else {
                    obj.remove(key);
                }
            }
            saved["updateTime"] = stamp.into();
            let data = document(&saved)?;
            exactly_one(tx.execute("UPDATE gcp_catalog_resources SET document=?,generation=generation+1 WHERE api=? AND name=? AND generation=?",params![data,api,name,generation])?)?;
            budget(tx)?;
            Ok(saved)
        }
        Action::Delete => {
            let related:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM gcp_catalog_resources WHERE api=?1 AND instr(name,?2||'/')=1) OR EXISTS(SELECT 1 FROM gcp_catalog_waiting WHERE api=?1 AND (resource=?2 OR instr(resource,?2||'/')=1))",params![api,name],|r|r.get(0))?;
            if related {
                return Err(unsupported());
            }
            exactly_one(tx.execute(
                "DELETE FROM gcp_catalog_resources WHERE api=? AND name=? AND generation=?",
                params![api, name, generation],
            )?)?;
            Ok(json!({}))
        }
        _ => Err(unsupported()),
    }
}
