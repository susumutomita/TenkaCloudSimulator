//! Each step reads one generation and commits its next request before the
//! interpreter starts. A pending request after restart is never replayed as Create.
//! The instance of a stack is one more request: it starts after all custom
//! resources, which cannot wait for it, and it stops before they are removed.
use super::{
    Result, callback, custom, custom_s3, events, internal,
    machines::{self, LIVE, Machines, Requested, STARTING},
    records::{Pending, Record},
    store,
};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use tenka_sim_core::Host;
mod request;
mod settle;
#[cfg(all(
    test,
    feature = "stack-rds",
    any(target_os = "linux", target_os = "macos")
))]
mod tests;
pub(crate) use request::Work;
use settle::{failed, settle};
use std::sync::Mutex;

pub(crate) struct Outcome {
    pub reason: String,
    pub started: bool,
    pub interrupted: bool,
}
enum Call {
    Function(Box<Work>),
    Start(Requested),
    Stop(Requested),
}
/// What the last call did. `Stop` holds why a machine may still run.
enum Last {
    Called(Outcome),
    Stop(std::result::Result<(), String>),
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
    let document = crate::shared::wire::encode(stack);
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
/// Whether a stack changes in steps, and not in the request alone.
pub(super) fn steps(stack: &Record) -> bool {
    machines::of(stack).is_some() || stack.resources.iter().any(|r| r.custom.is_some())
}
fn unfinished(stack: &Record) -> bool {
    stack.status.ends_with("_IN_PROGRESS") && steps(stack)
}
fn load(db: &Connection, id: &str) -> Result<Option<Record>> {
    db.query_row(
        "SELECT document FROM aws_cfn_stacks WHERE id=?",
        [id],
        |r| r.get::<_, String>(0),
    )
    .optional()?
    .map(|doc| serde_json::from_str(&doc).map_err(|_| internal()))
    .transpose()
}
/// A start is unwanted as soon as somebody deletes the stack.
fn creating(db: &Mutex<Connection>, id: &str) -> bool {
    db.lock()
        .is_ok_and(|db| matches!(load(&db, id), Ok(Some(s)) if s.status == "CREATE_IN_PROGRESS"))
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
    machines: Option<&dyn Machines>,
    id: &str,
    stopping: impl Fn() -> bool,
) -> Result<()> {
    let mut last = Last::Called(Outcome {
        interrupted: true,
        started: false,
        reason: "The simulator stopped before the function answered.".into(),
    });
    while !stopping() {
        let mut abandon = false;
        let work = loop {
            let mut db = context.state.lock().map_err(|_| internal())?;
            let tx = db.transaction()?;
            let Some(mut stack) = load(&tx, id)? else {
                return Ok(());
            };
            if !unfinished(&stack) {
                return Ok(());
            }
            if let Last::Called(last) = &last {
                for i in 0..stack.resources.len() {
                    if stack.resources[i]
                        .custom
                        .as_ref()
                        .is_some_and(|c| c.request.is_some())
                    {
                        settle(&tx, context.host, &mut stack, i, last)?;
                    }
                }
            }
            settle::machine(&tx, context.host, &mut stack, &last)?;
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
        last = match work {
            None => break,
            Some(Call::Function(work)) => Last::Called(context.run_custom(*work, &stopping)),
            Some(Call::Start(machine)) => {
                let unwanted = || stopping() || !creating(context.state, id);
                let result = machines
                    .ok_or_else(|| NO_MACHINES.to_owned())
                    .and_then(|m| m.start(&machine, &unwanted));
                Last::Called(Outcome {
                    started: result.is_ok(),
                    interrupted: false,
                    reason: result.err().unwrap_or_default(),
                })
            }
            Some(Call::Stop(machine)) => Last::Stop(
                machines
                    .ok_or_else(|| NO_MACHINES.to_owned())
                    .and_then(|m| m.stop(&machine)),
            ),
        };
    }
    Ok(())
}
const NO_MACHINES: &str = "This simulator runs without the option for virtual machines.";
fn next(tx: &Transaction<'_>, host: &dyn Host, stack: &mut Record) -> Result<(Option<Call>, bool)> {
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
                Ok(work) => return Ok((Some(Call::Function(Box::new(work))), false)),
                Err(msg) => {
                    failed(tx, host, stack, i, &msg, false, true)?;
                    break;
                }
            }
        }
    }
    if stack.status == "CREATE_IN_PROGRESS"
        && let Some(i) = machines::of(stack)
        && stack.resources[i].launch.is_empty()
    {
        events::append(
            tx,
            host,
            stack,
            Some(&stack.resources[i]),
            "CREATE_IN_PROGRESS",
            "",
        )?;
        stack.resources[i].launch = STARTING.into();
        let machine = Requested::new(stack, &stack.resources[i]);
        return Ok((Some(Call::Start(machine)), false));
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
    if let Some(i) = machines::of(stack)
        && matches!(stack.resources[i].launch.as_str(), STARTING | LIVE)
    {
        let machine = Requested::new(stack, &stack.resources[i]);
        return Ok((Some(Call::Stop(machine)), false));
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
            Ok(work) => return Ok((Some(Call::Function(Box::new(work))), false)),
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
