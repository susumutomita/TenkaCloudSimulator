//! VMware Cloud inventory over the existing Go tables. The embedding router
//! supplies the configured owner, authenticated exercise identity, decoded
//! provider-relative path and query pairs, and Host-derived times and UUIDs.
#[cfg(test)]
mod tests;

use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::Deserialize;
use serde_json::{Value, json};
use tenka_sim_rules::partners::vmware_cloud::{self as rules, Fault, Operation, invalid, missing};

type Result<T> = std::result::Result<T, Fault>;

fn internal() -> Fault {
    Fault(
        500,
        "INTERNAL_ERROR",
        "The simulator could not finish the request.".into(),
    )
}

fn database_error(_: rusqlite::Error) -> Fault {
    internal()
}

/// Call after the VMware schema is installed, only for an enabled provider.
/// On restart the original identifiers and creation time remain authoritative.
pub fn initialize(
    tx: &Transaction<'_>,
    org: &str,
    account: &str,
    now: &str,
) -> rusqlite::Result<String> {
    tx.execute(
        "INSERT INTO vmware_cloud_organization VALUES(1,?,?,?) ON CONFLICT DO NOTHING",
        [org, account, now],
    )?;
    tx.query_row(
        "SELECT id FROM vmware_cloud_organization WHERE singleton=1",
        [],
        |r| r.get(0),
    )
}

pub struct Request<'a> {
    pub owner: &'a str,
    pub subject: &'a str,
    pub method: &'a str,
    pub path: &'a str,
    pub query: &'a [(&'a str, &'a str)],
    pub body: &'a [u8],
    /// UTC with three fractional digits.
    pub now: &'a str,
    /// Fresh UUID v4 for a DELETE task. Unused for other operations.
    pub task_id: &'a str,
}

/// The router writes the returned body as application/json.
pub fn handle(db: &mut Connection, request: Request<'_>) -> (u16, Value) {
    match answer(db, &request) {
        Ok(value) => (200, value),
        Err(Fault(status, code, message)) => (
            status,
            json!({
                "status":status,"path":request.path,"retryable":false,
                "error_code":code,"error_messages":[message]
            }),
        ),
    }
}

fn entity(id: &str, created: &str, owner: &str) -> Value {
    json!({"id":id,"created":created,"updated":created,"version":1,
        "user_id":owner,"user_name":owner,"updated_by_user_id":owner,"updated_by_user_name":owner})
}

#[derive(Deserialize)]
struct Body {
    name: Option<Value>,
    #[serde(flatten)]
    extra: std::collections::BTreeMap<String, Value>,
}

fn body(bytes: &[u8], rename: bool) -> Result<Option<String>> {
    if bytes.len() > 65536 {
        return Err(Fault(
            413,
            "INVALID_REQUEST",
            "The request body is larger than 64 KiB.".into(),
        ));
    }
    if !rename && bytes.iter().all(u8::is_ascii_whitespace) {
        return Ok(None);
    }
    let malformed =
        || invalid("The request body must be one JSON object without repeated members.");
    if bytes.iter().find(|b| !b.is_ascii_whitespace()) != Some(&b'{') {
        return Err(malformed());
    }
    let fields: Body = serde_json::from_slice(bytes).map_err(|_| malformed())?;
    if let Some(name) = fields.extra.keys().next() {
        return Err(invalid(format!(
            "The member {:?} is not known.",
            name.chars().take(64).collect::<String>()
        )));
    }
    if !rename {
        if serde_json::from_slice::<Value>(bytes)
            .map_err(|_| malformed())?
            .get("name")
            .is_some()
        {
            return Err(invalid("The member \"name\" is not known."));
        }
        return Ok(None);
    }
    let value = fields.name.unwrap_or_default();
    if value.is_null() || value == "" || value.as_array().is_some_and(Vec::is_empty) {
        return Err(invalid("The member name is required."));
    }
    let name = value.as_str().unwrap_or_default();
    rules::text("The member name", name)?;
    Ok(Some(name.into()))
}

fn answer(db: &mut Connection, r: &Request<'_>) -> Result<Value> {
    use Operation::*;
    let parts: Vec<_> = r.path.trim_start_matches('/').split('/').collect();
    let (op, org) = match parts.as_slice() {
        ["vmc", "api", "orgs", rest @ ..] => (rules::route(r.method, rest), rest.first().copied()),
        _ => (
            Err(Fault(404, "NOT_FOUND", "The API has no such path.".into())),
            None,
        ),
    };
    if !rules::access(r.subject, r.owner, matches!(op, Ok(Orgs)))? {
        return Ok(json!([]));
    }
    let op = op?;
    let tx = db.transaction().map_err(database_error)?;
    let (id, account, created): (String, String, String) = tx
        .query_row(
            "SELECT id,account,created FROM vmware_cloud_organization WHERE singleton=1",
            [],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )
        .map_err(database_error)?;
    if org.is_some_and(|s| s != id) {
        return Err(if op == Org {
            missing("organization", "with this identifier")
        } else {
            rules::forbidden()
        });
    }
    let opts = rules::options(op, r.query)?;
    let name = body(r.body, matches!(op, Rename(_)))?;
    let value = match op {
        Orgs | Org => {
            let mut obj = entity(&id, &created, r.owner);
            obj["name"] = json!("tenkacloud-simulator");
            obj["display_name"] = json!("TenkaCloud Simulator");
            obj["project_state"] = json!("CREATED");
            if op == Orgs { json!([obj]) } else { obj }
        }
        Accounts if opts.other_provider => json!([]),
        Accounts => {
            let mut obj = entity(&account, &created, r.owner);
            obj["org_id"] = json!(id);
            obj["account_number"] = json!("000000000000");
            obj["state"] = json!("ACTIVE");
            json!([obj])
        }
        Tasks => documents(
            &tx,
            "SELECT document FROM vmware_cloud_tasks ORDER BY seq DESC",
            [],
            false,
        )?,
        Task(task) | Cancel(task) => {
            let found = document(
                &tx,
                "SELECT document FROM vmware_cloud_tasks WHERE id=?",
                "task",
                task,
            )?;
            if matches!(op, Cancel(_)) {
                return Err(invalid(
                    "The task has already ended, so it cannot be cancelled.",
                ));
            }
            found
        }
        Sddcs => documents(
            &tx,
            "SELECT document FROM vmware_cloud_sddcs WHERE ? OR deleted IS NULL ORDER BY seq",
            [opts.include_deleted],
            true,
        )?,
        Sddc(key) | Primary(key) | Rename(key) | Delete(key) => {
            let mut record = document(
                &tx,
                "SELECT document FROM vmware_cloud_sddcs WHERE id=?",
                "SDDC",
                key,
            )?;
            let sddc = record.get_mut("sddc").ok_or_else(internal)?;
            if matches!(op, Sddc(_)) {
                sddc.take()
            } else {
                rules::editable(
                    key,
                    sddc["sddc_state"].as_str().ok_or_else(internal)?,
                    opts.retain,
                )?;
                if matches!(op, Primary(_)) {
                    sddc.pointer_mut("/resource_config/clusters/0")
                        .ok_or_else(internal)?
                        .take()
                } else {
                    update(&tx, r, &id, key, record, name)?
                }
            }
        }
    };
    tx.commit().map_err(database_error)?;
    Ok(value)
}

fn decode(raw: &str) -> Result<Value> {
    serde_json::from_str(raw).map_err(|_| internal())
}

fn document(tx: &Transaction<'_>, sql: &str, kind: &str, key: &str) -> Result<Value> {
    let raw: Option<String> = tx
        .query_row(sql, [key], |row| row.get(0))
        .optional()
        .map_err(database_error)?;
    decode(&raw.ok_or_else(|| missing(kind, key))?)
}

fn documents(
    tx: &Transaction<'_>,
    sql: &str,
    args: impl rusqlite::Params,
    nested: bool,
) -> Result<Value> {
    let mut stmt = tx.prepare(sql).map_err(database_error)?;
    let mut rows = stmt.query(args).map_err(database_error)?;
    let mut items = Vec::new();
    while let Some(row) = rows.next().map_err(database_error)? {
        let mut item = decode(&row.get::<_, String>(0).map_err(database_error)?)?;
        items.push(if nested {
            item.get_mut("sddc").ok_or_else(internal)?.take()
        } else {
            item
        });
    }
    Ok(Value::Array(items))
}

fn update(
    tx: &Transaction<'_>,
    r: &Request<'_>,
    org: &str,
    key: &str,
    mut record: Value,
    name: Option<String>,
) -> Result<Value> {
    let sddc = &mut record["sddc"];
    let version = sddc["version"]
        .as_i64()
        .and_then(|v| v.checked_add(1))
        .ok_or_else(internal)?;
    sddc["version"] = json!(version);
    sddc["updated"] = json!(r.now);
    sddc["updated_by_user_id"] = json!(r.subject);
    sddc["updated_by_user_name"] = json!(r.subject);
    let deleted = if let Some(name) = name {
        sddc["name"] = json!(name);
        None
    } else {
        sddc["sddc_state"] = json!("DELETED");
        *sddc
            .pointer_mut("/resource_config/clusters")
            .ok_or_else(internal)? = json!([]);
        record["connections"] = Value::Null;
        Some(r.now)
    };
    tx.execute(
        "UPDATE vmware_cloud_sddcs SET document=?,deleted=? WHERE id=?",
        params![record.to_string(), deleted, key],
    )
    .map_err(database_error)?;
    if deleted.is_none() {
        return Ok(record["sddc"].take());
    }
    tx.execute("DELETE FROM vmware_cloud_sddcs WHERE deleted IS NOT NULL AND id<>? AND id NOT IN
        (SELECT id FROM vmware_cloud_sddcs WHERE deleted IS NOT NULL AND id<>? ORDER BY deleted DESC,seq DESC LIMIT 9)",[key,key]).map_err(database_error)?;
    let mut task = entity(r.task_id, r.now, r.subject);
    task["org_id"] = json!(org);
    task["task_type"] = json!("SDDC-DELETE");
    task["status"] = json!("FINISHED");
    task["progress_percent"] = json!(100);
    task["start_time"] = json!(r.now);
    task["end_time"] = json!(r.now);
    task["resource_type"] = json!("SDDC");
    task["resource_id"] = json!(key);
    tx.execute(
        "INSERT INTO vmware_cloud_tasks(document,id) VALUES(?,?)",
        params![task.to_string(), r.task_id],
    )
    .map_err(database_error)?;
    tx.execute(
        "DELETE FROM vmware_cloud_tasks WHERE seq<=(SELECT MAX(seq) FROM vmware_cloud_tasks)-500",
        [],
    )
    .map_err(database_error)?;
    Ok(task)
}
