//! Who changes a stack. The emulator's own records decide, so it also holds for a call
//! that did not pass this simulator and for a template of an earlier caller.
//! CloudTrail in the emulator names the operator for every call, but keeps the right
//! key.
use super::{
    Channel,
    asks::{StackEvent, UNREAD, Unproven, poll_for, time_at},
};
use crate::{
    clock::{Ctx, now},
    stacks::{at, text_at},
};
use anyhow::{Result, anyhow};
use serde::Deserialize;
use serde_json::{Value, json};
use std::time::Duration;
use time::OffsetDateTime;

const LOOKUP: &str = "com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101.LookupEvents";
const JSON: &str = "application/x-amz-json-1.1";
/// It covers the seconds to which CloudTrail rounds a time.
const SLACK: Duration = Duration::from_secs(2);
/// How much later a busy emulator can record a call.
const DELAY: Duration = Duration::from_secs(30);

/// The calls that start an operation of a stack.
const STARTS: [&str; 6] = [
    "CreateStack",
    "UpdateStack",
    "DeleteStack",
    "ExecuteChangeSet",
    "RollbackStack",
    "ContinueUpdateRollback",
];

/// What CloudTrail keeps of a CloudFormation call.
#[derive(Default, Deserialize)]
#[serde(rename_all = "camelCase", default)]
struct StackCall {
    event_name: String,
    error_code: Option<String>,
    user_identity: Option<Identity>,
    request_parameters: Option<Parameters>,
    response_elements: Option<Elements>,
}

#[derive(Default, Deserialize)]
#[serde(rename_all = "camelCase", default)]
struct Identity {
    access_key_id: Option<String>,
}

#[derive(Default, Deserialize)]
#[serde(rename_all = "camelCase", default)]
struct Parameters {
    stack_name: Option<String>,
    change_set_name: Option<String>,
}

#[derive(Default, Deserialize)]
#[serde(rename_all = "camelCase", default)]
struct Elements {
    operation_id: Option<String>,
}

/// An operation in the events of a stack.
#[derive(Clone, Debug, PartialEq, Eq)]
struct Operation {
    id: String,
    kind: String,
    start: OffsetDateTime,
    /// None while it runs.
    end: Option<OffsetDateTime>,
    /// The ID of a later rollback that can have the same caller.
    rollback: String,
}

impl Operation {
    fn of(event: StackEvent) -> Self {
        Self {
            id: event.operation,
            kind: event.kind,
            start: event.start,
            end: event.end,
            rollback: String::new(),
        }
    }

    fn deletes(&self) -> bool {
        self.kind == "DELETE_STACK"
    }
}

/// The newest operation that a call started, and the earlier ones whose calls can be
/// mistaken for that call.
#[derive(Debug, PartialEq, Eq)]
struct Running {
    operation: Operation,
    before: Vec<Operation>,
    /// Older events change nothing.
    complete: bool,
}

/// Finds the newest operation that a call started, and the ones of the same kind before
/// it, as long as the record of each call can come after the start of the next one.
/// `found` has the newest one first.
fn called(found: &[Operation]) -> Option<Running> {
    let mut all: Option<(Running, OffsetDateTime)> = None;
    for (i, one) in found.iter().enumerate() {
        // CloudFormation itself starts a rollback when the operation before it ends.
        // That rollback belongs to the caller of the operation.
        let follows = |earlier: &Operation| earlier.end.is_none_or(|end| end >= one.start);
        if one.kind == "ROLLBACK" && found.get(i + 1).is_some_and(follows) {
            continue;
        }
        let first = one.kind == "CREATE_STACK";
        match &mut all {
            None => {
                let running = Running {
                    operation: one.clone(),
                    before: Vec::new(),
                    complete: false,
                };
                all = Some((running, one.start));
            }
            Some((running, next)) => {
                if one.start < *next - SLACK - DELAY {
                    running.complete = true;
                    break;
                }
                if one.deletes() == running.operation.deletes() {
                    running.before.push(one.clone());
                    *next = one.start;
                }
            }
        }
        if let Some((running, _)) = &mut all
            && first
        {
            running.complete = true;
            break;
        }
    }
    all.map(|(running, _)| running)
}

/// What a stack tells about its last change without its events. A rollback belongs to
/// the change that it undoes.
#[derive(Clone, Debug)]
pub struct StackChange {
    pub created: OffsetDateTime,
    pub updated: Option<OffsetDateTime>,
    /// The IDs and the types of the last operations, the newest one first.
    pub operations: Vec<(String, String)>,
}

impl StackChange {
    pub fn start(&self) -> OffsetDateTime {
        self.updated
            .filter(|updated| *updated > self.created)
            .unwrap_or(self.created)
    }
}

impl Channel {
    /// The access keys of the calls that can have started the running operation of a
    /// stack. The right one is always among them.
    pub fn starters(&self, ctx: &Ctx, region: &str, stack: &str) -> Result<Vec<String>> {
        let unknown = || anyhow!("cannot find out who changes the stack");
        let (running, settled) = self.running(ctx, region, stack).map_err(|_| unknown())?;
        let more = settled.map(|end| Duration::try_from(end - now()).unwrap_or_default());
        let patience = self.times.patience + more.unwrap_or_default();
        poll_for(ctx, patience, |ctx| {
            self.callers(ctx, region, stack, &running, settled)
                .filter(|keys| !keys.is_empty())
                .ok_or_else(unknown)
        })
    }

    /// The emulator drops the older events of a large stack. Then the operations before
    /// can be missing, and only from the returned time on is it certain that every call
    /// has its record.
    fn running(
        &self,
        ctx: &Ctx,
        region: &str,
        stack: &str,
    ) -> Result<(Running, Option<OffsetDateTime>), Unproven> {
        let mut found: Vec<Operation> = Vec::new(); // the newest one first
        let mut running = None;
        self.events(ctx, region, stack, "", &mut |event| {
            if event.kind == "CREATE_CHANGESET" || found.iter().any(|one| one.id == event.operation)
            {
                return true;
            }
            found.push(Operation::of(event));
            running = called(&found);
            running.as_ref().is_none_or(|running| !running.complete)
        })?;
        let mut running = running.ok_or(UNREAD)?;
        let mut settled = None;
        if !running.complete {
            settled = Some(found[0].start + DELAY);
            let last = &found[found.len() - 1].id;
            if running.operation.kind == "ROLLBACK" && running.operation.id == *last {
                running.operation = self.rolled_back(ctx, region, stack, last)?;
            }
        }
        Ok((running, settled))
    }

    /// The operation that a rollback undoes, without its events.
    fn rolled_back(
        &self,
        ctx: &Ctx,
        region: &str,
        stack: &str,
        rollback: &str,
    ) -> Result<Operation, Unproven> {
        let last = self.last_change(ctx, region, stack)?;
        match last.operations.as_slice() {
            [(newest, _), (id, kind), ..] if newest == rollback => Ok(Operation {
                id: id.clone(),
                kind: kind.clone(),
                start: last.start(),
                end: None,
                rollback: rollback.into(),
            }),
            _ => Err(UNREAD),
        }
    }

    pub fn last_change(
        &self,
        ctx: &Ctx,
        region: &str,
        stack: &str,
    ) -> Result<StackChange, Unproven> {
        self.describe(ctx, region, "DescribeStacks", stack, &[], |root| {
            let stack = at(root, "DescribeStacksResult>Stacks>member").pop()?;
            let operations = at(stack, "LastOperations>member").into_iter();
            Some(StackChange {
                created: time_at(stack, "CreationTime")??,
                updated: time_at(stack, "LastUpdatedTime")?,
                operations: operations
                    .map(|one| (text_at(one, "OperationId"), text_at(one, "OperationType")))
                    .collect(),
            })
        })
    }

    /// The access keys of the calls that can have started an operation, or nothing if a
    /// record can still be missing. CloudTrail relates most calls to their operation.
    /// The others name only the stack. They count when every operation that they can
    /// belong to has its call.
    fn callers(
        &self,
        ctx: &Ctx,
        region: &str,
        stack: &str,
        running: &Running,
        settled: Option<OffsetDateTime>,
    ) -> Option<Vec<String>> {
        let (operation, before) = (&running.operation, &running.before);
        let since = before.last().unwrap_or(operation).start;
        let until = (operation.start + DELAY).max(settled.unwrap_or(OffsetDateTime::UNIX_EPOCH));
        let mut input = json!({"StartTime": (since - SLACK).unix_timestamp(),
            "EndTime": until.unix_timestamp(),
            "LookupAttributes": [{"AttributeKey": "EventSource",
                "AttributeValue": "cloudformation.amazonaws.com"}]});
        let (mut keys, mut exact, mut related) = (Vec::new(), Vec::new(), 0);
        loop {
            let page = self
                .emulator
                .json(ctx, region, "cloudtrail", JSON, LOOKUP, &input)
                .ok()?;
            for event in page["Events"].as_array().into_iter().flatten() {
                let text = event["CloudTrailEvent"].as_str().unwrap_or_default();
                let call: StackCall = serde_json::from_str(text).ok()?;
                let failed = call.error_code.is_some_and(|code| !code.is_empty());
                if failed || !STARTS.contains(&call.event_name.as_str()) {
                    continue;
                }
                let key = call.user_identity.and_then(|who| who.access_key_id);
                let key = key.unwrap_or_default();
                let id = call.response_elements.and_then(|all| all.operation_id);
                let id = id.unwrap_or_default();
                if id == operation.id && operation.rollback.is_empty() {
                    return Some(vec![key]);
                }
                if !id.is_empty() {
                    if id == operation.id || id == operation.rollback {
                        // Nobody can tell whether CloudFormation started the rollback.
                        exact.push(key);
                    } else if before.iter().any(|one| one.id == id) {
                        related += 1;
                    }
                    continue;
                }
                let named = call.request_parameters.unwrap_or_default();
                if (call.event_name == "DeleteStack") == operation.deletes()
                    && self.names_stack(ctx, region, stack, &named).ok()?
                {
                    related += 1;
                    keys.push(key);
                }
            }
            let next = page["NextToken"].as_str().unwrap_or_default();
            if next.is_empty() {
                break;
            }
            if input["NextToken"] == next {
                return None; // The pages have no end.
            }
            input["NextToken"] = Value::from(next);
        }
        if settled.is_some_and(|settled| now() < settled) {
            None
        } else if !exact.is_empty() {
            Some(exact)
        } else {
            (related > before.len()).then_some(keys)
        }
    }

    /// Whether a call names a stack. The ARN of a change set does not show its stack.
    fn names_stack(
        &self,
        ctx: &Ctx,
        region: &str,
        stack: &str,
        call: &Parameters,
    ) -> Result<bool, Unproven> {
        let mut name = call.stack_name.clone().unwrap_or_default();
        let change = call.change_set_name.as_deref().unwrap_or_default();
        if name.is_empty() && change.starts_with("arn:") {
            let field = [("ChangeSetName", change)];
            name = self.describe(ctx, region, "DescribeChangeSet", "", &field, |root| {
                Some(text_at(root, "DescribeChangeSetResult>StackId"))
            })?;
        }
        Ok(name == stack || stack.split('/').nth(1) == Some(&name))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn operation(id: &str, kind: &str, start: i64, end: Option<i64>) -> Operation {
        let at = |seconds| OffsetDateTime::from_unix_timestamp(1_700_000_000 + seconds).unwrap();
        Operation {
            id: id.into(),
            kind: kind.into(),
            start: at(start),
            end: end.map(at),
            rollback: String::new(),
        }
    }

    /// The ID of the found operation, those before it and whether that is all.
    fn summary(found: &[Operation]) -> String {
        let running = called(found).unwrap();
        let before = running.before.iter().map(|one| one.id.as_str());
        let before = before.collect::<Vec<_>>().join(",");
        format!("{} {before} {}", running.operation.id, running.complete)
    }

    #[test]
    fn a_rollback_belongs_to_the_operation_that_it_undoes() {
        let create = operation("create", "CREATE_STACK", 0, Some(5));
        let update = operation("update", "UPDATE_STACK", 100, Some(110));
        let undo = operation("undo", "ROLLBACK", 110, None);
        assert_eq!(summary(std::slice::from_ref(&create)), "create  true");
        assert_eq!(
            summary(&[undo.clone(), update.clone(), create.clone()]),
            "update  true"
        );
        // Without the event before it, nobody can tell.
        assert_eq!(summary(std::slice::from_ref(&undo)), "undo  false");
        // Somebody called this one.
        let asked = operation("asked", "ROLLBACK", 111, None);
        assert_eq!(summary(&[asked, update.clone()]), "asked update false");
        // The record of the earlier call can come after the start of the next one.
        let again = operation("again", "UPDATE_STACK", 120, None);
        let ended = operation("delete", "DELETE_STACK", 115, Some(116));
        assert_eq!(
            summary(&[again.clone(), ended, update, create.clone()]),
            "again update true"
        );
        let soon = operation("create", "CREATE_STACK", 90, Some(95));
        assert_eq!(summary(&[again, soon]), "again create true");
        assert!(called(&[]).is_none());
    }
}
