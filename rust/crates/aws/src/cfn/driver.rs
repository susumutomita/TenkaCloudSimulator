//! Each step reads one generation and commits its next request before the
//! interpreter starts. A pending request after restart is never replayed as Create.
use super::{
    Result, callback, custom, custom_s3, events, internal,
    records::{Pending, Record},
    store,
};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use tenka_sim_core::Host;
mod request;
mod settle;
pub(crate) use request::Work;
use settle::{failed, settle};
use std::sync::Mutex;

pub(crate) struct Outcome {
    pub reason: String,
    pub started: bool,
    pub interrupted: bool,
}
fn reason(text: &str) -> String {
    let mut clean: String = text
        .chars()
        .map(|c| if c.is_control() { ' ' } else { c })
        .collect();
    if clean.len() > 1024 {
        clean.truncate(clean.floor_char_boundary(1021));
        clean.push_str("...");
    }
    clean
}
fn change(
    tx: &Transaction<'_>,
    host: &dyn Host,
    stack: &mut Record,
    status: &str,
    message: &str,
) -> Result<()> {
    stack.status = status.into();
    stack.status_reason = reason(message);
    events::append(tx, host, stack, None, status, &stack.status_reason)
}
const OVERSIZED: &str = "The saved state of the stack exceeds 16 MiB.";
fn save(tx: &Transaction<'_>, stack: &Record) -> Result<()> {
    let document = crate::parameters::wire::encode(stack);
    if document.len() > tenka_sim_rules::cfn::DOCUMENT_BYTES {
        return Err(super::Error::validation(OVERSIZED));
    }
    if tx.execute(
        "UPDATE aws_cfn_stacks SET document=? WHERE id=?",
        params![document, stack.id],
    )? != 1
    {
        return Err(internal());
    }
    tx.execute("DELETE FROM aws_cfn_events WHERE stack_id=?1 AND sequence<=(SELECT sequence FROM aws_cfn_events WHERE stack_id=?1 ORDER BY sequence DESC LIMIT 1 OFFSET 1000)",[&stack.id])?;
    Ok(())
}
fn reference(p: &Pending) -> callback::Ref {
    callback::Ref {
        stack_id: p.stack_id.clone(),
        request_id: p.request_id.clone(),
        invocation_id: p.invocation_id.clone(),
    }
}
pub(super) fn begin_delete(
    tx: &Transaction<'_>,
    host: &dyn Host,
    stack: &mut Record,
) -> Result<()> {
    if stack.status == "DELETE_IN_PROGRESS" {
        return Ok(());
    }
    for c in stack.resources.iter().filter_map(|r| r.custom.as_ref()) {
        if c.state.is_empty()
            && let Some(p) = &c.request
        {
            match callback::cancel(tx, host, &reference(p)) {
                Ok(()) | Err(callback::Error::NotPending) => {}
                Err(_) => return Err(internal()),
            }
        }
    }
    change(tx, host, stack, "DELETE_IN_PROGRESS", "")?;
    save(tx, stack)
}
fn unfinished(stack: &Record) -> bool {
    stack.status.ends_with("_IN_PROGRESS") && stack.resources.iter().any(|r| r.custom.is_some())
}
pub fn pending(db: &Mutex<Connection>) -> Result<Vec<String>> {
    let db = db.lock().map_err(|_| internal())?;
    let mut stmt = db.prepare("SELECT document FROM aws_cfn_stacks ORDER BY id")?;
    let mut ids = Vec::new();
    for doc in stmt.query_map([], |r| r.get::<_, String>(0))? {
        if let Ok(stack) = serde_json::from_str::<Record>(&doc?)
            && unfinished(&stack)
        {
            ids.push(stack.id)
        }
    }
    Ok(ids)
}
pub fn drive(
    context: &crate::lambda::Context<'_>,
    id: &str,
    stopping: impl Fn() -> bool,
) -> Result<()> {
    let mut last = Outcome {
        interrupted: true,
        started: false,
        reason: "The simulator stopped before the function answered.".into(),
    };
    while !stopping() {
        let mut abandon = false;
        let work = loop {
            let mut db = context.state.lock().map_err(|_| internal())?;
            let tx = db.transaction()?;
            let Some(doc) = tx
                .query_row(
                    "SELECT document FROM aws_cfn_stacks WHERE id=?",
                    [id],
                    |r| r.get::<_, String>(0),
                )
                .optional()?
            else {
                return Ok(());
            };
            let mut stack: Record = serde_json::from_str(&doc).map_err(|_| internal())?;
            if !unfinished(&stack) {
                return Ok(());
            }
            for i in 0..stack.resources.len() {
                if stack.resources[i]
                    .custom
                    .as_ref()
                    .is_some_and(|c| c.request.is_some())
                {
                    settle(&tx, context.host, &mut stack, i, &last)?;
                }
            }
            if abandon {
                stack.outputs.clear();
                stack.deferred = None;
                for c in stack.resources.iter_mut().filter_map(|r| r.custom.as_mut()) {
                    c.declared = serde_json::Value::Null;
                    c.attributes.clear();
                }
                if stack.status == "CREATE_IN_PROGRESS" {
                    change(
                        &tx,
                        context.host,
                        &mut stack,
                        "ROLLBACK_IN_PROGRESS",
                        OVERSIZED,
                    )?;
                }
            }
            let (work, removed) = next(&tx, context.host, &mut stack)?;
            if !removed && let Err(error) = save(&tx, &stack) {
                if error.1 == OVERSIZED && !abandon {
                    tx.rollback()?;
                    abandon = true;
                    continue;
                }
                return Err(error);
            }
            tx.commit()?;
            break work;
        };
        let Some(work) = work else { break };
        last = context.run_custom(work, &stopping);
    }
    Ok(())
}
fn next(tx: &Transaction<'_>, host: &dyn Host, stack: &mut Record) -> Result<(Option<Work>, bool)> {
    if stack.status == "CREATE_IN_PROGRESS" {
        for i in 0..stack.resources.len() {
            if stack.resources[i]
                .custom
                .as_ref()
                .is_none_or(|c| !c.state.is_empty())
            {
                continue;
            }
            match request::prepare(tx, host, stack, i, "Create")? {
                Ok(work) => return Ok((Some(work), false)),
                Err(msg) => {
                    failed(tx, host, stack, i, &msg, false, true)?;
                    break;
                }
            }
        }
    }
    if stack.status == "CREATE_IN_PROGRESS" {
        match custom::finish(stack) {
            Ok(()) => {
                change(tx, host, stack, "CREATE_COMPLETE", "")?;
                return Ok((None, false));
            }
            Err(e) => {
                stack.outputs.clear();
                change(tx, host, stack, "ROLLBACK_IN_PROGRESS", &format!("{e}."))?;
            }
        }
    }
    if !unfinished(stack) {
        return Ok((None, false));
    }
    for i in (0..stack.resources.len()).rev() {
        let r = &mut stack.resources[i];
        let Some(c) = &mut r.custom else { continue };
        if matches!(c.state.as_str(), "" | "GONE") {
            continue;
        }
        if r.retain {
            c.state = "GONE".into();
            events::append(
                tx,
                host,
                stack,
                Some(&stack.resources[i]),
                "DELETE_SKIPPED",
                "",
            )?;
            continue;
        }
        match request::prepare(tx, host, stack, i, "Delete")? {
            Ok(work) => return Ok((Some(work), false)),
            Err(msg) => {
                failed(tx, host, stack, i, &msg, false, false)?;
                return Ok((None, false));
            }
        }
    }
    let deleting = stack.status == "DELETE_IN_PROGRESS";
    tx.execute_batch("SAVEPOINT stack_removal")?;
    let result = store::remove_native(tx, host, stack, deleting);
    if result.is_err() {
        tx.execute_batch("ROLLBACK TO stack_removal")?;
    }
    tx.execute_batch("RELEASE stack_removal")?;
    if let Err(e) = result {
        let message = if e.0 == "InternalFailure" {
            "The simulator could not remove the native resources of the stack."
        } else {
            &e.1
        };
        change(
            tx,
            host,
            stack,
            if deleting {
                "DELETE_FAILED"
            } else {
                "ROLLBACK_FAILED"
            },
            message,
        )?;
        return Ok((None, false));
    }
    if !deleting {
        let msg = stack.status_reason.clone();
        stack.resources.clear();
        stack.deferred = None;
        change(tx, host, stack, "ROLLBACK_COMPLETE", &msg)?;
    }
    Ok((None, deleting))
}
