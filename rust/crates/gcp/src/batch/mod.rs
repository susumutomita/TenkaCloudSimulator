//! Metadata of saved Batch jobs. The HTTP layer adds the saved specification only
//! for admitted requests. No job worker or execution runtime is registered.
mod http_api;
mod withdraw;
use crate::PROJECT;
use crate::front::{Result, missing, wrong};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
pub use http_api::{capabilities, handle, owns};
use rusqlite::{OptionalExtension, Row, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::collections::BTreeMap;

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Inventory {
    pub jobs: Vec<JobMetadata>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub next_page_token: Option<String>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct JobMetadata {
    pub name: String,
    pub uid: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub priority: Option<String>,
    pub create_time: String,
    pub update_time: String,
    pub status: JobStatus,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct JobStatus {
    pub state: String,
    pub task_groups: BTreeMap<&'static str, GroupStatus>,
}

#[derive(Debug, Serialize)]
pub struct GroupStatus {
    pub counts: BTreeMap<String, String>,
}

const JOBS: &str = "SELECT seq, id, uid, created, updated, state, priority FROM gcp_batch_jobs
    WHERE project=?1 AND location=?2";

fn metadata(tx: &Transaction<'_>, parent: &str, row: &Row<'_>) -> rusqlite::Result<JobMetadata> {
    let mut statement = tx
        .prepare_cached("SELECT state, count(*) FROM gcp_batch_tasks WHERE job=? GROUP BY state")?;
    let counts = statement
        .query_map([row.get::<_, i64>(0)?], |r| {
            Ok((r.get::<_, String>(0)?, r.get::<_, i64>(1)?.to_string()))
        })?
        .collect::<rusqlite::Result<_>>()?;
    let priority: i64 = row.get(6)?;
    let id: String = row.get(1)?;
    Ok(JobMetadata {
        name: format!("{parent}/jobs/{id}"),
        uid: row.get(2)?,
        priority: (priority != 0).then(|| priority.to_string()),
        create_time: row.get(3)?,
        update_time: row.get(4)?,
        status: JobStatus {
            state: row.get(5)?,
            task_groups: BTreeMap::from([("group0", GroupStatus { counts })]),
        },
    })
}

fn parent(location: &str) -> String {
    format!("projects/{}/locations/{location}", PROJECT.get())
}

/// Read a job summary from an existing Batch database.
pub fn describe(tx: &Transaction<'_>, location: &str, id: &str) -> Result<JobMetadata> {
    let parent = parent(location);
    tx.query_row(
        &format!("{JOBS} AND id=?3"),
        [PROJECT.get(), location, id],
        |row| metadata(tx, &parent, row),
    )
    .optional()?
    .ok_or_else(|| missing(format!("Resource {parent}/jobs/{id} was not found.")))
}

fn page(prefix: &str, page_size: &str, page_token: &str, first: &str) -> Result<(usize, String)> {
    let size = if page_size.is_empty() {
        0
    } else {
        page_size
            .parse::<i32>()
            .map_err(|_| wrong("Invalid pageSize."))?
    };
    let size = match size {
        ..0 => return Err(wrong("Invalid pageSize.")),
        0 => 25,
        n => n.min(50) as usize,
    };
    let after = if page_token.is_empty() {
        first.to_owned()
    } else {
        URL_SAFE_NO_PAD
            .decode(page_token)
            .ok()
            .and_then(|raw| String::from_utf8(raw).ok())
            .and_then(|text| text.strip_prefix(prefix).map(str::to_owned))
            .filter(|key| !key.is_empty())
            .ok_or_else(|| wrong("Invalid page token for this list."))?
    };
    Ok((size, after))
}

/// List one region using the Go simulator's order and page token format.
pub fn inventory(
    tx: &Transaction<'_>,
    location: &str,
    order_by: &str,
    page_size: &str,
    page_token: &str,
) -> Result<Inventory> {
    let (column, comparison, direction) = match order_by {
        "name" => ("id", ">", "ASC"),
        "name desc" => ("id", "<", "DESC"),
        "create_time" => ("seq", ">", "ASC"),
        "" | "create_time desc" => ("seq", "<", "DESC"),
        _ => {
            return Err(wrong(
                r#"orderBy must be "name", "name desc", "create_time" or "create_time desc"."#,
            ));
        }
    };
    let prefix = format!("{location}/{column}{comparison}/");
    let (size, after) = page(&prefix, page_size, page_token, "")?;
    // Only the constants selected above enter the SQL text.
    let mut stmt = tx.prepare(&format!(
        "{JOBS} AND (?3='' OR {column}{comparison}?3)
        ORDER BY {column} {direction} LIMIT ?4"
    ))?;
    let mut rows = stmt.query(params![PROJECT.get(), location, after, size as i64 + 1])?;
    let parent = parent(location);
    let mut jobs = Vec::new();
    let mut next_page_token = None;
    while let Some(row) = rows.next()? {
        jobs.push(metadata(tx, &parent, row)?);
        if jobs.len() == size {
            let key = if column == "id" {
                row.get::<_, String>(1)?
            } else {
                row.get::<_, i64>(0)?.to_string()
            };
            if rows.next()?.is_some() {
                next_page_token = Some(URL_SAFE_NO_PAD.encode(format!("{prefix}{key}")));
            }
            break;
        }
    }
    Ok(Inventory {
        jobs,
        next_page_token,
    })
}

/// Read a previously recorded operation without changing its job.
pub fn operation(tx: &Transaction<'_>, location: &str, id: &str) -> Result<Value> {
    let name = format!("{}/operations/{id}", parent(location));
    let [target, verb, created, ended]: [String; 4] = tx
        .query_row(
            "SELECT target, verb, created, ended FROM gcp_batch_operations
         WHERE project=? AND location=? AND id=?",
            [PROJECT.get(), location, id],
            |r| Ok([r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?]),
        )
        .optional()?
        .ok_or_else(|| missing(format!("Resource {name} was not found.")))?;
    let mut op = json!({
        "name": name,
        "done": !ended.is_empty(),
        "metadata": {
            "@type": "type.googleapis.com/google.cloud.batch.v1.OperationMetadata",
            "createTime": created, "target": target, "verb": verb, "apiVersion": "v1"
        }
    });
    if !ended.is_empty() {
        let response = match verb.as_str() {
            "cancel" => "type.googleapis.com/google.cloud.batch.v1.CancelJobResponse",
            "delete" => "type.googleapis.com/google.protobuf.Empty",
            _ => return Err("Unknown Batch operation".into()),
        };
        op["metadata"]["endTime"] = json!(ended);
        op["response"] = json!({"@type":response});
    }
    Ok(op)
}

// Match the fields persisted by Batch, without forwarding unknown JSON members.
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
struct Event {
    r#type: String,
    description: String,
    event_time: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    task_state: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    task_execution: Option<Execution>,
}

#[derive(Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
struct Execution {
    exit_code: i32,
}

fn task_group(
    tx: &Transaction<'_>,
    location: &str,
    job: &str,
    group: &str,
) -> Result<(i64, String)> {
    let name = format!("{}/jobs/{job}", parent(location));
    let seq = tx
        .query_row(
            "SELECT seq FROM gcp_batch_jobs WHERE project=? AND location=? AND id=?",
            [PROJECT.get(), location, job],
            |row| row.get(0),
        )
        .optional()?
        .ok_or_else(|| missing(format!("Resource {name} was not found.")))?;
    let group_name = format!("{name}/taskGroups/{group}");
    if group != "group0" {
        return Err(missing(format!("Resource {group_name} was not found.")));
    }
    Ok((seq, group_name))
}

fn task_resource(group_name: &str, row: &Row<'_>) -> Result<Value> {
    let index: i64 = row.get(0)?;
    let state: String = row.get(1)?;
    let events: Vec<Event> = serde_json::from_str(&row.get::<_, String>(2)?)?;
    Ok(json!({
        "name": format!("{group_name}/tasks/{index}"),
        "status": {"state": state, "statusEvents": events},
    }))
}

/// Read one saved task by its canonical decimal index.
pub fn task(
    tx: &Transaction<'_>,
    location: &str,
    job: &str,
    group: &str,
    id: &str,
) -> Result<Value> {
    let (seq, name) = task_group(tx, location, job, group)?;
    let mut statement =
        tx.prepare("SELECT task, state, events FROM gcp_batch_tasks WHERE job=? AND task=?")?;
    let mut rows = statement.query(params![seq, id])?;
    if let Some(row) = rows.next()?
        && row.get::<_, i64>(0)?.to_string() == id
    {
        return task_resource(&name, row);
    }
    Err(missing(format!(
        "Resource {name}/tasks/{id} was not found."
    )))
}

/// Return saved tasks in numeric order, scoped to one job and group.
pub fn tasks(
    tx: &Transaction<'_>,
    location: &str,
    job: &str,
    group: &str,
    page_size: &str,
    page_token: &str,
) -> Result<Value> {
    let prefix = format!("{location}/{job}/{group}/");
    let (size, after) = page(&prefix, page_size, page_token, "-1")?;
    let (seq, name) = task_group(tx, location, job, group)?;
    let mut statement = tx.prepare(
        "SELECT task, state, events FROM gcp_batch_tasks WHERE job=? AND task>? ORDER BY task LIMIT ?"
    )?;
    let mut rows = statement.query(params![seq, after, size as i64 + 1])?;
    let mut tasks = Vec::new();
    let mut result = json!({});
    while let Some(row) = rows.next()? {
        tasks.push(task_resource(&name, row)?);
        if tasks.len() == size {
            let index: i64 = row.get(0)?;
            if rows.next()?.is_some() {
                result["nextPageToken"] = json!(URL_SAFE_NO_PAD.encode(format!("{prefix}{index}")));
            }
            break;
        }
    }
    result["tasks"] = Value::Array(tasks);
    Ok(result)
}

#[cfg(test)]
mod tests;
