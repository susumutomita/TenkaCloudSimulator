//! Read-only projections of the Go Batch tables. These are not complete Job
//! resources. Never read the job spec (runnables and environment) for inventory.
use crate::PROJECT;
use crate::front::{Result, missing, wrong};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rusqlite::{OptionalExtension, Row, Transaction, params};
use serde::Serialize;
use serde_json::{Value, json};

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
    pub create_time: String,
    pub update_time: String,
    pub status: JobStatus,
}

#[derive(Debug, Serialize)]
pub struct JobStatus {
    pub state: String,
}

const JOBS: &str = "SELECT seq, id, uid, created, updated, state FROM gcp_batch_jobs
    WHERE project=?1 AND location=?2";

fn metadata(parent: &str, row: &Row<'_>) -> rusqlite::Result<JobMetadata> {
    let id: String = row.get(1)?;
    Ok(JobMetadata {
        name: format!("{parent}/jobs/{id}"),
        uid: row.get(2)?,
        create_time: row.get(3)?,
        update_time: row.get(4)?,
        status: JobStatus { state: row.get(5)? },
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
        |row| metadata(&parent, row),
    )
    .optional()?
    .ok_or_else(|| missing(format!("Resource {parent}/jobs/{id} was not found.")))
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
    let prefix = format!("{location}/{column}{comparison}/");
    let after = if page_token.is_empty() {
        String::new()
    } else {
        URL_SAFE_NO_PAD
            .decode(page_token)
            .ok()
            .and_then(|raw| String::from_utf8(raw).ok())
            .and_then(|text| text.strip_prefix(&prefix).map(str::to_owned))
            .filter(|key| !key.is_empty())
            .ok_or_else(|| wrong("Invalid page token for this list."))?
    };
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
        jobs.push(metadata(&parent, row)?);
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

#[cfg(test)]
mod tests {
    use super::*;
    use crate::front::Fault;
    use rusqlite::Connection;

    #[test]
    fn regional_inventory() -> Result<()> {
        let mut db = Connection::open_in_memory()?;
        let tx = db.transaction()?;
        // Only metadata columns exist. The inventory cannot depend on a runnable.
        tx.execute_batch(
            "CREATE TABLE gcp_batch_jobs(
            seq INTEGER PRIMARY KEY, project TEXT, location TEXT, id TEXT, uid TEXT,
            created TEXT, updated TEXT, state TEXT)",
        )?;
        let list = |order, token| inventory(&tx, "us-central1", order, "1", token);
        assert_eq!(json!(list("", "")?), json!({"jobs":[]}));
        for (project, location, id) in [
            (PROJECT.get(), "us-central1", "a"),
            (PROJECT.get(), "us-central1", "b"),
            ("other", "us-central1", "c"),
            (PROJECT.get(), "us-east1", "d"),
        ] {
            tx.execute(
                "INSERT INTO gcp_batch_jobs
                VALUES(NULL,?,?,?,?,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','QUEUED')",
                [project, location, id, id],
            )?;
        }
        let first = list("", "")?;
        assert_eq!(first.jobs[0].uid, "b");
        assert_eq!(list("name desc", "")?.jobs[0].uid, "b");
        assert_eq!(list("create_time", "")?.jobs[0].uid, "a");
        assert_eq!(inventory(&tx, "us-central1", "", "0", "")?.jobs.len(), 2);
        let token = first.next_page_token.unwrap();
        assert_eq!(
            URL_SAFE_NO_PAD.decode(&token).unwrap(),
            b"us-central1/seq</2"
        );
        let last = list("create_time desc", &token)?;
        assert_eq!(last.jobs[0].uid, "a");
        assert!(last.next_page_token.is_none());
        let named = list("name", "")?;
        assert_eq!(named.jobs[0].uid, "a");
        assert_eq!(
            list("name", named.next_page_token.as_deref().unwrap())?.jobs[0].uid,
            "b"
        );
        assert!(matches!(list("name", &token), Err(Fault::Refused(e)) if e.code == 400));
        assert!(
            matches!(inventory(&tx, "us-east1", "", "", &token), Err(Fault::Refused(e)) if e.code == 400)
        );
        assert!(
            matches!(inventory(&tx, "us-east1", "", "-1", ""), Err(Fault::Refused(e)) if e.code == 400)
        );
        assert_eq!(describe(&tx, "us-central1", "a")?.status.state, "QUEUED");
        assert!(
            matches!(describe(&tx, "us-central1", "c"), Err(Fault::Refused(e)) if e.code == 404)
        );
        Ok(())
    }

    #[test]
    fn recorded_operations() -> Result<()> {
        let mut db = Connection::open_in_memory()?;
        let tx = db.transaction()?;
        tx.execute_batch("CREATE TABLE gcp_batch_operations(
            project TEXT, location TEXT, id TEXT, target TEXT, verb TEXT, created TEXT, ended TEXT)")?;
        for (id, verb, end) in [
            ("one", "cancel", ""),
            ("two", "cancel", "2026-01-01T00:00:05Z"),
            ("three", "delete", "2026-01-01T00:00:06Z"),
        ] {
            tx.execute(
                "INSERT INTO gcp_batch_operations
                VALUES(?,'us-central1',?,'jobs/a',?,'2026-01-01T00:00:00Z',?)",
                [PROJECT.get(), id, verb, end],
            )?;
        }
        let pending = operation(&tx, "us-central1", "one")?;
        assert_eq!(pending["done"], false);
        assert!(pending.get("response").is_none());
        assert!(pending["metadata"].get("endTime").is_none());
        let done = operation(&tx, "us-central1", "two")?;
        assert_eq!(done["done"], true);
        assert_eq!(done["metadata"]["endTime"], "2026-01-01T00:00:05Z");
        assert_eq!(
            done["response"]["@type"],
            "type.googleapis.com/google.cloud.batch.v1.CancelJobResponse"
        );
        assert_eq!(
            operation(&tx, "us-central1", "three")?["response"]["@type"],
            "type.googleapis.com/google.protobuf.Empty"
        );
        assert!(
            matches!(operation(&tx, "us-east1", "one"), Err(Fault::Refused(e)) if e.code == 404)
        );
        Ok(())
    }
}
