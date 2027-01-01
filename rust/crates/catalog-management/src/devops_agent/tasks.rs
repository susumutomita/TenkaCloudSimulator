//! Backlog tasks. Only a request for a local alarm investigation finishes here,
//! so every other task waits until it is canceled.
use super::{MODEL, TASK, invalid, investigations};
use rusqlite::{Transaction, params};
use tenka_sim_aws_catalog::{
    agent_records,
    attach::{Checked, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{Row, read},
    value::Canonical,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

/// A bound of the simulator.
const TASKS: i64 = 1000;
const CANCELED: &str = "CANCELED";
const PRIORITIES: [&str; 5] = ["CRITICAL", "HIGH", "MEDIUM", "LOW", "MINIMAL"];

pub(super) fn check(input: &mut Fields) -> Checked {
    if text(input, "taskType") == "RELEASE_TESTING" {
        return Err(invalid("A task of type RELEASE_TESTING cannot be created."));
    }
    if input.contains_key("reference") {
        return Err(invalid(
            "reference.associationId names no association of the agent space: the simulator serves no associations.",
        ));
    }
    Ok(())
}

pub(super) fn record(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    // No operation deletes a task, so canceled ones would block a full space
    // for good. The oldest of them makes room.
    if read::count_kind(tx, MODEL, &row.region, TASK, &row.parent)? >= TASKS {
        tx.execute(
            "DELETE FROM aws_catalog_resources WHERE arn=(SELECT arn FROM aws_catalog_resources
             WHERE service=? AND region=? AND kind=? AND parent=? AND json_extract(document,'$.status')=? ORDER BY seq LIMIT 1)",
            params![MODEL, row.region, TASK, row.parent, CANCELED],
        )?;
    }
    investigations::record(q, tx, row)
}

pub(super) fn cancels(input: &mut Fields) -> Checked {
    match text(input, "taskStatus") {
        CANCELED => Ok(()),
        _ => Err(invalid("Only cancellation is supported.")),
    }
}

pub(super) fn cancelable(
    _: &mut Lookup<'_, '_, '_, '_>,
    _: &Transaction<'_>,
    previous: &Row,
    _: &Row,
) -> Result<()> {
    if text(&previous.document, "status") == investigations::COMPLETED {
        return Err(invalid("A completed investigation cannot be canceled.").into());
    }
    Ok(())
}

/// The restrictions of ListBacklogTasks.
pub(super) fn listable(input: &mut Fields) -> Checked {
    let sent = |member: &str| match input.get("filter") {
        Some(Raw::Object(filter)) => filter.contains_key(member),
        _ => false,
    };
    let (priority, status, kind) = (sent("priority"), sent("status"), sent("taskType"));
    let urgent = text(input, "sortField") == "PRIORITY";
    let reason = if priority && status && !kind {
        "Tasks cannot be filtered by priority and status without a taskType."
    } else if urgent && (sent("createdAfter") || sent("createdBefore")) {
        "Tasks cannot be sorted by priority with createdAfter or createdBefore."
    } else if urgent && (priority || status) && !kind {
        "Tasks that are filtered by priority or status alone can only be sorted by creation time."
    } else {
        return Ok(());
    };
    Err(invalid(reason))
}

pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    super::reads(q, |q, space| {
        let mut tasks = read::list(q.db, MODEL, &q.call.region, TASK, &space.id)?;
        if let Some(Canonical::Object(filter)) = input.get("filter") {
            tasks.retain(|task| wanted(filter, &task.document));
        }
        let urgent = text(q.input, "sortField") == "PRIORITY";
        // The most urgent task has the highest place, as the newest one has.
        let place = |task: &Row| match urgent {
            true => (urgency(text(&task.document, "priority")) << 48) + task.seq,
            false => task.seq,
        };
        let descending = text(q.input, "order") != "ASC";
        agent_records::page(q, input, "tasks", tasks, place, descending, |task| {
            task.document.clone()
        })
    })
}

fn urgency(priority: &str) -> i64 {
    let after = PRIORITIES.iter().rev().position(|one| *one == priority);
    after.map_or(PRIORITIES.len() as i64 + 1, |after| after as i64 + 1)
}

fn wanted(filter: &Input, task: &Fields) -> bool {
    let among = |member: &str| match filter.get(member) {
        Some(Canonical::Array(wanted)) => wanted
            .iter()
            .any(|one| matches!(one, Canonical::String(one) if one == text(task, member))),
        _ => true,
    };
    // No task is linked to another one here.
    !filter.contains_key("primaryTaskId")
        && ["priority", "status", "taskType"].into_iter().all(among)
        && between(
            text(task, "createdAt"),
            filter.get("createdAfter"),
            filter.get("createdBefore"),
        )
}

/// Whether a stored time is at or after one bound and before the other. A bound
/// that the request leaves out is met.
pub(super) fn between(at: &str, after: Option<&Canonical>, before: Option<&Canonical>) -> bool {
    let Ok(at) = OffsetDateTime::parse(at, &Rfc3339) else {
        return false;
    };
    let from = !matches!(after, Some(Canonical::Timestamp(from)) if at < *from);
    from && !matches!(before, Some(Canonical::Timestamp(until)) if at >= *until)
}
