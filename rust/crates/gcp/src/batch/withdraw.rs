//! Complete a cancellation or deletion in one local transaction. Jobs that
//! would need a worker to stop or finish a task remain untouched.
use super::{Event, operation, parent};
use crate::front::{Result, missing, one, precondition, unserved};
use crate::{PROJECT, message, moment, retention::History};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::Value;
use tenka_sim_core::Host;

pub(super) enum Change {
    Cancel,
    Delete,
}

fn stamp(host: &dyn Host) -> String {
    let now = host.unix_nanos();
    format!(
        "{}.{:06}Z",
        moment::seconds(now).trim_end_matches('Z'),
        now.rem_euclid(moment::SECOND) / 1000
    )
}

fn event(host: &dyn Host, description: String, task_state: Option<String>) -> Event {
    Event {
        r#type: "STATUS_CHANGED".into(),
        description,
        event_time: stamp(host),
        task_state,
        task_execution: None,
    }
}

pub(super) fn apply(
    tx: &Transaction<'_>,
    host: &dyn Host,
    location: &str,
    id: &str,
    change: Change,
) -> Result<Value> {
    let project = PROJECT.get();
    let target = format!("{}/jobs/{id}", parent(location));
    let (seq, state, events): (i64, String, String) = tx
        .query_row(
            "SELECT seq,state,events FROM gcp_batch_jobs WHERE project=? AND location=? AND id=?",
            [project, location, id],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )
        .optional()?
        .ok_or_else(|| missing(format!("Resource {target} was not found.")))?;
    let verb = match change {
        Change::Cancel if !matches!(state.as_str(), "QUEUED" | "SCHEDULED" | "RUNNING") => {
            return Err(precondition(format!(
                "Only a job that is QUEUED, SCHEDULED or RUNNING can be cancelled; this one is {state}."
            )));
        }
        Change::Delete if state == "DELETION_IN_PROGRESS" => {
            return Err(precondition("The job is already being deleted."));
        }
        Change::Cancel => "cancel",
        Change::Delete => "delete",
    };
    if !matches!(
        state.as_str(),
        "QUEUED" | "SUCCEEDED" | "FAILED" | "CANCELLED"
    ) || tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_batch_tasks WHERE job=? AND state='RUNNING')",
        [seq],
        |row| row.get::<_, bool>(0),
    )? {
        return Err(unserved(
            "Changing an active Batch job requires the Batch worker.",
        ));
    }
    let op_id = format!("operation-{}", message::uuid(host)?);
    tx.execute(
        "INSERT INTO gcp_batch_operations(project,location,id,job,target,verb,created)
         VALUES(?,?,?,?,?,?,?)",
        params![project, location, op_id, seq, target, verb, stamp(host)],
    )?;
    History::Batch.newest(tx, project, 1000)?;
    match change {
        Change::Delete => {
            one(tx.execute("DELETE FROM gcp_batch_jobs WHERE seq=?", [seq])?)?;
        }
        Change::Cancel => {
            let mut history: Vec<Event> = serde_json::from_str(&events)?;
            history.push(event(
                host,
                format!(
                    "Job state is set from QUEUED to CANCELLATION_IN_PROGRESS for job {target}."
                ),
                None,
            ));
            let mut query = tx.prepare("SELECT task,events FROM gcp_batch_tasks WHERE job=? AND state='PENDING' ORDER BY task")?;
            let pending = query
                .query_map([seq], |r| Ok((r.get::<_, i64>(0)?, r.get::<_, String>(1)?)))?
                .collect::<rusqlite::Result<Vec<_>>>()?;
            for (task, raw) in pending {
                let mut events: Vec<Event> = serde_json::from_str(&raw)?;
                events.push(event(
                    host,
                    "Task state is updated from PENDING to UNEXECUTED: the job ended before the task ran.".into(),
                    Some("UNEXECUTED".into()),
                ));
                one(tx.execute(
                    "UPDATE gcp_batch_tasks SET state='UNEXECUTED',events=? WHERE job=? AND task=?",
                    params![serde_json::to_string(&events)?, seq, task],
                )?)?;
            }
            let done = event(
                host,
                format!(
                    "Job state is set from CANCELLATION_IN_PROGRESS to CANCELLED for job {target}."
                ),
                None,
            );
            let ended = done.event_time.clone();
            history.push(done);
            one(tx.execute(
                "UPDATE gcp_batch_jobs SET state='CANCELLED',events=?1,updated=?2,ended=?2
                 WHERE seq=?3",
                params![serde_json::to_string(&history)?, ended, seq],
            )?)?;
        }
    }
    tx.execute(
        "UPDATE gcp_batch_operations SET ended=? WHERE job=? AND ended=''",
        params![stamp(host), seq],
    )?;
    operation(tx, location, &op_id)
}
