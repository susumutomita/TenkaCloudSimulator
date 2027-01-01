use super::*;
use crate::page::Page;
use rusqlite::{OptionalExtension, Transaction, params};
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
pub(super) fn exactly_one(n: usize) -> Result<()> {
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

fn list(
    tx: &Transaction<'_>,
    op: &Operation<'_>,
    input: Input,
    parent: &str,
    kind: &str,
) -> Result<Value> {
    let history = op.api == "dataplex" && kind == "operations";
    let option = |name: &str| input.query.get(name).map(|value| value.as_ref());
    let (size, token) = (option("pageSize"), option("pageToken"));
    // The pinned AIP operations list is unpaged unless a page option is supplied.
    let whole = history && size.is_none() && token.is_none();
    let mut page = Page::new(parent, kind, size, token).map_err(invalid)?;
    if whole {
        page.size = dataplex::history::LIMIT.into();
    }
    let sql = if history {
        "SELECT seq,document FROM gcp_catalog_operations WHERE api=? AND scope=? AND 'operations'=? AND seq>? ORDER BY seq LIMIT ?"
    } else {
        "SELECT seq,document FROM gcp_catalog_resources WHERE api=? AND parent=? AND collection=? AND seq>? ORDER BY seq LIMIT ?"
    };
    let mut stmt = tx.prepare(sql)?;
    let bindings = params![op.api, parent, kind, page.after, page.size + 1];
    let rows = stmt.query_map(bindings, |row| Ok((row.get(0)?, row.get::<_, String>(1)?)))?;
    let (items, next) = page.take(rows.map(|row| -> Result<_> {
        let (seq, data) = row?;
        Ok((seq, serde_json::from_str(&data).map_err(|_| internal())?))
    }))?;
    let mut out = json!({(op.list_key()?): items});
    if let Some(token) = next {
        out["nextPageToken"] = token.into();
    }
    Ok(out)
}

pub(super) fn next(tx: &Transaction<'_>) -> Result<i64> {
    Ok(tx.query_row(
        "UPDATE gcp_catalog_sequence SET next=next+1 WHERE id=1 RETURNING next-1",
        [],
        |r| r.get(0),
    )?)
}

pub(super) fn run(
    tx: &Transaction<'_>,
    op: &Operation<'_>,
    input: Input,
    stamp: &str,
    host: &dyn tenka_sim_core::Host,
    dry: bool,
) -> Result<Value> {
    let api = op.api;
    let mut parent = match op.location {
        Some(loc) => format!("projects/{PROJECT}/locations/{loc}"),
        None => format!("projects/{PROJECT}"),
    };
    let c = op.collection;
    let kind = c["ID"].as_str().ok_or_else(internal)?;
    if api == "dataplex" {
        if kind == "operations" && op.action == Action::Get {
            return dataplex::history::get(tx, &parent, op.id.ok_or_else(internal)?);
        }
        if let Some(ancestor) = c["Parent"].as_str() {
            let parts: Vec<_> = op.resource.split('/').collect();
            let end = parts
                .len()
                .checked_sub(if op.id.is_some() { 2 } else { 1 })
                .ok_or_else(internal)?;
            parent.push('/');
            parent.push_str(&parts.get(4..end).ok_or_else(internal)?.join("/"));
            if matches!(op.action, Action::List | Action::Create) {
                let found: bool = tx.query_row(
                    "SELECT EXISTS(SELECT 1 FROM gcp_catalog_resources WHERE api=? AND name=? AND collection=?)",
                    params![api, parent, ancestor],
                    |r| r.get(0),
                )?;
                if !found {
                    return Err(Failure(
                        404,
                        "NOT_FOUND",
                        format!("Resource '{parent}' was not found."),
                    ));
                }
            }
        }
    }
    if op.action == Action::List {
        return list(tx, op, input, &parent, kind);
    }
    let mut body = input.body;
    let id = if op.action == Action::Create {
        match c["IDParam"].as_str() {
            Some(param) => input.query.get(param).map(String::as_str),
            None => body["name"].as_str(),
        }
        .filter(|v| {
            if api == "dataplex" {
                dataplex::valid_id(v)
            } else {
                catalog::valid_id(api, v)
            }
        })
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
        if api == "dataplex" {
            dataplex::history::generate(host, op, &mut body)?;
        }
        let data = document(&body)?;
        if dry {
            return Ok(body);
        }
        let seq = next(tx)?;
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
    if api == "dataplex" {
        let tag = match op.action {
            Action::Patch => body["etag"]
                .as_str()
                .filter(|_| saved.get("etag").is_some()),
            Action::Delete => input
                .query
                .get("etag")
                .map(String::as_str)
                .filter(|s| !s.is_empty()),
            _ => None,
        };
        if tag.is_some_and(|t| saved["etag"] != t) {
            return Err(Failure(
                409,
                "ABORTED",
                "The etag does not match the current resource.".into(),
            ));
        }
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
                if key == "etag" && api == "dataplex" {
                    continue;
                }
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
            if api == "dataplex" {
                dataplex::history::generate(host, op, &mut saved)?;
            }
            let data = document(&saved)?;
            if dry {
                return Ok(saved);
            }
            exactly_one(tx.execute("UPDATE gcp_catalog_resources SET document=?,generation=generation+1 WHERE api=? AND name=? AND generation=?",params![data,api,name,generation])?)?;
            budget(tx)?;
            Ok(saved)
        }
        Action::Delete => {
            let related:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM gcp_catalog_resources WHERE api=?1 AND instr(name,?2||'/')=1) OR EXISTS(SELECT 1 FROM gcp_catalog_waiting WHERE api=?1 AND (resource=?2 OR instr(resource,?2||'/')=1))",params![api,name],|r|r.get(0))?;
            if related && api == "dataplex" {
                return Err(Failure(
                    400,
                    "FAILED_PRECONDITION",
                    format!("Resource '{name}' still has children."),
                ));
            }
            if related {
                return Err(unsupported());
            }
            if dry {
                return Ok(json!({}));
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
