//! Sends the tasks that are due, one at a time.
use super::{
    queues::{self, Queue, end_tasks},
    rules,
    tasks::{self, Attempt, Task},
};
use crate::delivery::{self, Marks, Outcome, Target};
use crate::front::Result;
use crate::jobs::{Next, Work, transact};
use crate::{PROJECT, moment, rest::go_json};
use rusqlite::{Connection, Transaction, params};
use std::{sync::Mutex, time::Duration};
use tenka_sim_core::Host;

pub fn step(work: &Work<'_>) -> Result<Next> {
    send_next(work.db, work.host, &|target, marks| {
        delivery::send(work, target, marks)
    })
}

/// Makes one attempt. No transaction is open while the application works. After
/// a failure of the simulator the task is still due, also after a restart.
pub fn send_next(
    db: &Mutex<Connection>,
    host: &dyn Host,
    send: &dyn Fn(&Target, &Marks) -> Result<Outcome>,
) -> Result<Next> {
    let (queue, task) = match transact(db, |tx| take(tx, host))? {
        Turn::Attempt(taken) => *taken,
        Turn::Wait(wait) => return Ok(Next::In(Duration::from_nanos(wait))),
    };
    let mut target = task.spec.request.clone();
    target.app_engine_routing = queue.routed(&task).cloned();
    let mut marks = vec![
        ("X-AppEngine-QueueName", queue.id.clone()),
        ("X-AppEngine-TaskName", task.id.clone()),
        (
            "X-AppEngine-TaskRetryCount",
            (task.dispatches - 1).to_string(),
        ),
        ("X-AppEngine-TaskExecutionCount", task.responses.to_string()),
        (
            "X-AppEngine-TaskETA",
            format!("{:.6}", task.due as f64 / 1000.0),
        ),
    ];
    if task.previous > 0 {
        let previous = task.previous.to_string();
        marks.push(("X-AppEngine-TaskPreviousResponse", previous));
    }
    let outcome = send(&target, &marks)?;
    transact(db, |tx| {
        finish(tx, host.unix_nanos(), &queue, task, outcome)
    })?;
    Ok(Next::Step)
}

enum Turn {
    Attempt(Box<(Queue, Task)>),
    /// Nanoseconds until there is something to do.
    Wait(u64),
}

/// The task of a queue that is first.
struct First {
    seq: i64,
    due: i64,
    forced: bool,
}

/// Starts the next attempt.
fn take(tx: &Transaction<'_>, host: &dyn Host) -> Result<Turn> {
    let now = host.unix_nanos();
    let now_ms = moment::millis(now);
    expire(tx, host, now_ms)?;
    let mut wait = rules::IDLE_MS * 1_000_000;
    let mut chosen: Option<(rules::Turn, Queue, First)> = None;
    for mut queue in waiting(tx, host)? {
        let first = tx.query_row(
            "SELECT * FROM (SELECT seq, due, 1 FROM gcp_cloudtasks_tasks WHERE queue=?1 AND forced>0 ORDER BY due LIMIT 1)
             UNION ALL SELECT * FROM (SELECT seq, due, 0 FROM gcp_cloudtasks_tasks WHERE queue=?1 ORDER BY due, seq LIMIT 1) LIMIT 1",
            [queue.seq],
            |r| {
                Ok(First {
                    seq: r.get(0)?,
                    due: r.get(1)?,
                    forced: r.get(2)?,
                })
            },
        )?;
        if !first.forced {
            if queue.paused {
                continue;
            }
            let tokens = queue.bucket.refill(&queue.limits, now_ms) * 1_000_000;
            let due = i128::from(first.due) * 1_000_000 - now;
            let left = due.max(tokens.into());
            if left > 0 {
                wait = left.min(wait.into()) as i64;
                continue;
            }
        }
        let turn = rules::Turn {
            forced: first.forced,
            served: queue.served,
        };
        if chosen
            .as_ref()
            .is_none_or(|(best, ..)| turn.is_before(best))
        {
            chosen = Some((turn, queue, first));
        }
    }
    let Some((_, mut queue, first)) = chosen else {
        return Ok(Turn::Wait(wait as u64));
    };
    if !first.forced {
        queue.bucket.tokens -= 1.0;
    }
    tx.execute(
        "UPDATE gcp_cloudtasks_queues SET tokens=?, refilled=?, served=(SELECT max(served)+1 FROM gcp_cloudtasks_queues) WHERE seq=?",
        params![queue.bucket.tokens, queue.bucket.refilled, queue.seq],
    )?;
    let found = tx.query_row(
        &format!("{} seq=?", tasks::COLUMNS),
        [first.seq],
        tasks::read,
    )?;
    let mut task = match found {
        Ok(task) => task,
        Err(damage) => {
            // It keeps its place until its age ends it, and holds back no other.
            host.log(&format!("Cloud Tasks leaves out a task: {damage}"));
            tx.execute(
                "UPDATE gcp_cloudtasks_tasks SET forced=0, due=created+? WHERE seq=?",
                [rules::MAX_AGE_MS, first.seq],
            )?;
            return Ok(Turn::Wait(0));
        }
    };
    task.dispatches += 1;
    if task.first == 0 {
        task.first = now_ms;
    }
    task.last = Attempt {
        schedule_time: moment::stamp_ms(task.due),
        dispatch_time: moment::stamp(now),
        ..Attempt::default()
    };
    // 2 is a run that a caller asked for and that is under way: one that a stop
    // interrupts is made again.
    let forced = if first.forced { 2 } else { 0 };
    tx.execute(
        "UPDATE gcp_cloudtasks_tasks SET forced=?, dispatches=?, first=?, last=? WHERE seq=?",
        params![
            forced,
            task.dispatches,
            task.first,
            go_json(&task.last)?,
            task.seq
        ],
    )?;
    Ok(Turn::Attempt(Box::new((queue, task))))
}

/// The queues that have a task. One that cannot be read does not hold back the
/// others.
fn waiting(tx: &Transaction<'_>, host: &dyn Host) -> Result<Vec<Queue>> {
    let found = tx
        .prepare(&format!(
            "{} AND EXISTS(SELECT 1 FROM gcp_cloudtasks_tasks t WHERE t.queue=gcp_cloudtasks_queues.seq) ORDER BY seq",
            queues::COLUMNS
        ))?
        .query_map([PROJECT.get()], queues::read)?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let readable = found.into_iter().filter_map(|queue| {
        queue
            .inspect_err(|damage| host.log(&format!("Cloud Tasks leaves out a queue: {damage}")))
            .ok()
    });
    Ok(readable.collect())
}

/// Ends the tasks that are too old.
fn expire(tx: &Transaction<'_>, host: &dyn Host, now: i64) -> Result<()> {
    let before = now - rules::MAX_AGE_MS;
    let is_old: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_cloudtasks_tasks WHERE created<=?)",
        [before],
        |r| r.get(0),
    )?;
    if is_old {
        for queue in waiting(tx, host)? {
            end_tasks(tx, queue.seq, "created<=?", before, now)?;
        }
    }
    Ok(())
}

/// Records the response of an attempt. A success and the last failure end the
/// task. A task that was deleted meanwhile stays deleted.
fn finish(
    tx: &Transaction<'_>,
    now: i128,
    queue: &Queue,
    mut task: Task,
    outcome: Outcome,
) -> Result<()> {
    let passed = (now - i128::from(task.first) * 1_000_000) as i64;
    if outcome.is_ok() || queue.retry.is_over(task.dispatches, passed) {
        return end_tasks(tx, queue.seq, "seq=?", task.seq, moment::millis(now));
    }
    task.last.response_time = moment::stamp(now);
    task.last.response_status = Some(outcome.status);
    let again = now + i128::from(queue.retry.backoff.after(task.dispatches));
    // A run that was asked for meanwhile stays, with its time.
    tx.execute(
        "UPDATE gcp_cloudtasks_tasks SET responses=responses+1, previous=?, last=?, due=CASE WHEN forced=1 THEN due ELSE ? END, forced=(forced=1) WHERE seq=?",
        params![
            outcome.http,
            go_json(&task.last)?,
            moment::millis(again),
            task.seq
        ],
    )?;
    Ok(())
}
