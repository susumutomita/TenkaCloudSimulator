//! What a custom resource asks about its stack before it changes anything: whether the
//! stack still waits for it, has the resource and may do it. Nothing in a request
//! proves that.
use super::{Channel, request::CustomRequest};
use crate::{
    clock::Ctx,
    emulator::read,
    form::Form,
    ports::Principal,
    provision::{Fault, Word, new_fault},
    stacks::{StackResource, at, question, text_at, unknown_to_stacks, xml},
};
use anyhow::{Error, Result, ensure};
use http::Method;
use regex::Regex;
use roxmltree::Node;
use serde::Deserialize;
use std::{
    collections::{BTreeMap, BTreeSet},
    fmt,
    sync::LazyLock,
    time::Duration,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

/// Why a request may not change a resource.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Unproven(pub &'static str);

/// The answer for a resource that the stack does not have or does not change now.
pub const FOREIGN: Unproven = Unproven("it does not belong to a stack that is changing it");
/// A stack or a resource that CloudFormation does not know.
pub const MISSING: Unproven = Unproven("it does not exist");
/// Nobody knows.
pub const UNREAD: Unproven =
    Unproven("it cannot be checked, because the AWS Emulator does not describe its stack");

impl fmt::Display for Unproven {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.0)
    }
}

impl std::error::Error for Unproven {}

/// Makes the reason of a refusal public.
pub fn about(operation: impl Into<Word>, field: impl Into<Word>, error: impl Into<Error>) -> Error {
    let error = error.into();
    match error.downcast_ref::<Unproven>() {
        Some(reason) => new_fault(operation, field, reason.0).into(),
        None => error,
    }
}

/// An action on a resource that a stack needs a permission for.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct StackAction {
    pub name: &'static str,
    pub resource: String,
    /// Condition keys that only this action has.
    pub stated: BTreeMap<String, String>,
}

impl StackAction {
    pub fn new(name: &'static str, resource: impl Into<String>) -> Self {
        Self {
            name,
            resource: resource.into(),
            stated: BTreeMap::new(),
        }
    }

    #[must_use]
    pub fn stating(mut self, key: &str, value: &str) -> Self {
        self.stated.insert(key.into(), value.into());
        self
    }
}

/// An event of a stack or of one of its resources. The events of an operation have
/// the same kind, start and end.
#[derive(Clone, Debug)]
pub struct StackEvent {
    pub resource: StackResource,
    pub operation: String,
    pub kind: String,
    pub start: OffsetDateTime,
    /// None while the operation runs.
    pub end: Option<OffsetDateTime>,
}

/// A function of a stack.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct StackFunction {
    pub arn: String,
    pub role: String,
}

/// A time in an answer, or none if it is absent.
pub fn time_at(node: Node<'_, '_>, path: &str) -> Option<Option<OffsetDateTime>> {
    match text_at(node, path).as_str() {
        "" => Some(None),
        text => OffsetDateTime::parse(text, &Rfc3339).ok().map(Some),
    }
}

impl StackEvent {
    fn of(node: Node<'_, '_>) -> Option<Self> {
        let operation = text_at(node, "OperationId");
        Some(Self {
            resource: StackResource::of(node),
            start: time_at(node, "StartTime")?.filter(|_| !operation.is_empty())?,
            operation,
            kind: text_at(node, "OperationType"),
            end: time_at(node, "EndTime")?,
        })
    }
}

/// The user ID of a session: the ID of its role and its name.
static SESSION: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^(AROA[A-Z0-9]{8,64}):([\w+=,.@-]{1,64})$").expect("the pattern is valid")
});

const STACK: &str = "DescribeStacksResult>Stacks>member";

/// The field of the only stack in an answer to DescribeStacks.
pub fn stack_text(root: Node<'_, '_>, name: &str) -> String {
    text_at(root, &format!("{STACK}>{name}"))
}

impl Channel {
    /// Refuses what the stack itself may not do. `field` names the property that the
    /// resource comes from.
    pub fn allow(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        field: &'static str,
        action: StackAction,
    ) -> Result<()> {
        self.allow_all(ctx, region, request, field, &[action])
    }

    /// The same for several actions. CloudFormation works as the service role of the
    /// stack, or else in the name of the caller. If several callers are possible, each
    /// of them needs the permissions. The first action stands for all of them if nobody
    /// can be asked.
    pub fn allow_all(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        field: &'static str,
        actions: &[StackAction],
    ) -> Result<()> {
        let Some(first) = actions.first() else {
            return Ok(());
        };
        let refuse = |why: &'static str| Error::from(new_fault(first.name, field, why));
        let permit = |mut principal: Principal, role: &'static str| {
            actions.iter().try_for_each(|one| {
                principal.stated.clone_from(&one.stated);
                let resource = std::slice::from_ref(&one.resource);
                self.policies
                    .permit(ctx, region, &principal, role, one.name, field, resource)
            })
        };
        let stack = self.describe(ctx, region, "DescribeStacks", &request.stack, &[], |root| {
            let known = !stack_text(root, "StackStatus").is_empty();
            known.then(|| stack_text(root, "RoleARN"))
        });
        let role = stack.map_err(|_| refuse("the service role of the stack cannot be read"))?;
        if !role.is_empty() {
            let principal = Principal {
                arn: role,
                session: "AWSCloudFormation".into(),
                ..Principal::default()
            };
            return permit(principal, "the service role of the stack");
        }
        let keys = self
            .starters(ctx, region, &request.stack)
            .map_err(|_| refuse("the caller that changes the stack cannot be found"))?;
        for key in keys {
            if key == self.emulator.operator().key {
                continue; // The operator may do everything.
            }
            let grant = self.grants.with_key(&key).filter(|grant| !grant.limited);
            let parts = grant.as_ref().and_then(|grant| {
                let parts = SESSION.captures(&grant.session)?;
                Some((parts.get(1)?.as_str(), parts.get(2)?.as_str()))
            });
            let Some((id, session)) = parts else {
                return Err(refuse(
                    "the session that changes the stack cannot be evaluated. Give the stack a service role, or assume the role through the simulator without session policies, tags and MFA",
                ));
            };
            let arn = self
                .emulator
                .role_with_id(ctx, region, id)
                .map_err(|_| refuse("the role that changes the stack cannot be found"))?;
            let principal = Principal {
                arn,
                id: id.into(),
                session: session.into(),
                forwarded: true,
                stated: BTreeMap::new(),
            };
            permit(principal, "the role that changes the stack")?;
        }
        Ok(())
    }

    /// Asks CloudFormation. A change set with an ARN needs no stack. `pairs` are more
    /// fields; those without a value are left out. `read` gets the root of the answer
    /// and returns None if the answer lacks something.
    pub fn describe<T>(
        &self,
        ctx: &Ctx,
        region: &str,
        action: &str,
        stack: &str,
        pairs: &[(&str, &str)],
        read: impl FnOnce(Node<'_, '_>) -> Option<T>,
    ) -> Result<T, Unproven> {
        let form = asked(action, stack, pairs);
        let (data, status) = self
            .emulator
            .query(ctx, region, "cloudformation", &form)
            .map_err(|_| UNREAD)?;
        if unknown_to_stacks(&form, status, &data) {
            return Err(MISSING);
        }
        let answer = (status == 200).then(|| xml(&data, read).ok().flatten());
        answer.flatten().ok_or(UNREAD)
    }

    /// Waits for the stack of a request to have a resource with this type and physical
    /// ID. The emulator starts a custom resource first. It lists the other resources
    /// only after it has created all that need no answer of a custom resource, one
    /// table after another. So another answer is final only if the operation is over.
    pub fn owns(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        logical: &str,
        kind: &str,
        physical: &str,
    ) -> Result<(), Unproven> {
        if physical.is_empty() {
            return Err(FOREIGN);
        }
        loop {
            let found = self.poll(ctx, |ctx| {
                let resource = self.listed(ctx, region, &request.stack, logical)?;
                let same = resource.is_some_and(|resource| {
                    resource.kind == kind
                        && resource.physical == physical
                        && !resource.status.starts_with("DELETE_")
                });
                same.then_some(()).ok_or(FOREIGN)
            });
            if found != Err(FOREIGN) || self.asks(ctx, region, request).is_err() {
                return found;
            }
        }
    }

    /// One resource of a stack, or none if the stack has none. A resource needs a type,
    /// a status and, unless it ends, a physical ID.
    pub fn listed(
        &self,
        ctx: &Ctx,
        region: &str,
        stack: &str,
        logical: &str,
    ) -> Result<Option<StackResource>, Unproven> {
        let pairs = [("LogicalResourceId", logical)];
        let found = self.describe(
            ctx,
            region,
            "DescribeStackResource",
            stack,
            &pairs,
            |root| {
                let row = at(root, "DescribeStackResourceResult>StackResourceDetail").pop()?;
                let row = StackResource::of(row);
                let whole = !row.kind.is_empty()
                    && !row.status.is_empty()
                    && (!row.physical.is_empty() || row.status.starts_with("DELETE_"));
                whole.then_some(row)
            },
        );
        match found {
            Ok(found) => Ok(Some(found)),
            Err(MISSING) => Ok(None),
            Err(error) => Err(error),
        }
    }

    /// Waits until the running operation of the stack is the one that sent the request.
    /// So a message that arrives again when its stack is at rest has no effect, and a
    /// late one cannot undo a rollback that has begun since. The resources of the stack
    /// do not suffice: a rollback removes them from the list, or leaves them complete,
    /// while it still changes them. The events of the resource do not either, because
    /// the AWS Emulator records them ahead of time and drops the older ones of a large
    /// stack, even while the operation runs. Each event that is left names the start of
    /// its operation. The result is the status of the stack and that start.
    pub fn asks(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
    ) -> Result<(String, OffsetDateTime), Unproven> {
        self.poll(ctx, |ctx| {
            let stack = self.describe(ctx, region, "DescribeStacks", &request.stack, &[], |root| {
                let rows = at(root, &format!("{STACK}>LastOperations>member"));
                let mut ids = rows.into_iter().map(|row| text_at(row, "OperationId"));
                let status = stack_text(root, "StackStatus");
                (!status.is_empty()).then(|| (status, ids.next()))
            });
            let (status, running) = stack.map_err(|_| UNREAD)?;
            if !status.ends_with("_IN_PROGRESS") {
                return Err(FOREIGN);
            }
            let running = running.ok_or(UNREAD)?;
            let mut began = None;
            self.events(ctx, region, &request.stack, &running, &mut |event| {
                began = Some(event.start);
                false
            })?;
            let began = began.ok_or(UNREAD)?;
            // The queue counts whole milliseconds.
            if began >= request.sent + Duration::from_millis(1) {
                return Err(FOREIGN);
            }
            Ok((status, began))
        })
    }

    /// Reads the events of a stack, or those of one operation, the newest one first,
    /// until `next` wants no more. An empty operation means all of them.
    pub fn events(
        &self,
        ctx: &Ctx,
        region: &str,
        stack: &str,
        operation: &str,
        next: &mut dyn FnMut(StackEvent) -> bool,
    ) -> Result<(), Unproven> {
        let mut token = String::new();
        let mut seen = BTreeSet::new();
        loop {
            let pairs = [("OperationId", operation), ("NextToken", &token)];
            let page = self.describe(ctx, region, "DescribeEvents", stack, &pairs, |root| {
                let rows = at(root, "DescribeEventsResult>OperationEvents>member");
                let events = rows.into_iter().map(StackEvent::of).collect::<Vec<_>>();
                Some((events, text_at(root, "DescribeEventsResult>NextToken")))
            });
            let (events, following) = page.map_err(|_| UNREAD)?;
            for event in events {
                let event = event
                    .filter(|event| operation.is_empty() || event.operation == operation)
                    .ok_or(UNREAD)?;
                if !next(event) {
                    return Ok(());
                }
            }
            if following.is_empty() {
                return Ok(());
            }
            if !seen.insert(following.clone()) {
                return Err(UNREAD); // The pages have no end.
            }
            token = following;
        }
    }

    /// Refuses with `taken` if another resource of the stack with the type of this one
    /// has the physical ID.
    pub fn unused(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        physical: &str,
        taken: Fault,
    ) -> Result<()> {
        const LISTS: &str = "DescribeStackResources";
        let rows = self.describe(ctx, region, LISTS, &request.stack, &[], |root| {
            let rows = at(root, "DescribeStackResourcesResult>StackResources>member");
            Some(rows.into_iter().map(StackResource::of).collect::<Vec<_>>())
        });
        let unread = "the resources of the stack cannot be read";
        let taken_by_another = rows
            .map_err(|_| new_fault(LISTS, "StackId", unread))?
            .iter()
            .any(|row| {
                row.kind == request.kind
                    && row.physical == physical
                    && row.logical != request.logical
            });
        ensure!(!taken_by_another, taken);
        Ok(())
    }

    /// The physical ID that a stack got for a resource since its caller's last change
    /// began, or an empty text. It is not complete if the emulator has dropped events of
    /// the change. A rollback is an operation of its own and follows that change.
    pub fn created_arn(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
    ) -> Result<(String, bool), Unproven> {
        let (mut change, mut arn, mut complete) = (String::new(), String::new(), false);
        self.poll(ctx, |ctx| {
            self.events(ctx, region, &request.stack, "", &mut |event| {
                if event.kind.ends_with("ROLLBACK") || event.kind == "CREATE_CHANGESET" {
                    return true;
                }
                if change.is_empty() {
                    change.clone_from(&event.operation);
                }
                let row = event.resource;
                let first = row.physical == request.stack && row.status == "CREATE_IN_PROGRESS";
                if event.operation != change || first {
                    complete = true;
                } else if row.logical == request.logical
                    && row.kind == request.kind
                    && row.status == "CREATE_COMPLETE"
                    && row.physical.starts_with("arn:")
                {
                    arn = row.physical;
                }
                !complete && arn.is_empty()
            })
        })?;
        Ok((arn, complete))
    }

    /// Repeats an attempt until it succeeds. It returns the last failure after the
    /// patience of the channel, which also bounds the attempt that still runs.
    pub fn poll<T, E>(&self, ctx: &Ctx, attempt: impl FnMut(&Ctx) -> Result<T, E>) -> Result<T, E> {
        poll_for(ctx, self.times.patience, attempt)
    }

    /// A function of a stack, or none if the function does not exist. The emulator
    /// writes the tag, and no caller can.
    pub fn stack_function(
        &self,
        ctx: &Ctx,
        region: &str,
        stack: &str,
        name: &str,
    ) -> Result<Option<StackFunction>> {
        #[derive(Default, Deserialize)]
        #[serde(default, rename_all = "PascalCase")]
        struct Answer {
            configuration: Option<Configuration>,
            tags: Option<BTreeMap<String, Option<String>>>,
        }
        #[derive(Default, Deserialize)]
        #[serde(default, rename_all = "PascalCase")]
        struct Configuration {
            function_arn: Option<String>,
            role: Option<String>,
        }
        let path = format!("/2015-03-31/functions/{name}");
        let call = crate::emulator::Call::new(region, "lambda", Method::GET, &path);
        let (data, status) = read(self.emulator.call_as(ctx, self.emulator.operator(), call))?;
        if status == 404 {
            return Ok(None);
        }
        let answer = (status == 200).then(|| serde_json::from_slice::<Answer>(&data).ok());
        let Some(answer) = answer.flatten() else {
            anyhow::bail!("cannot read the function {name} (HTTP {status})");
        };
        let tags = answer.tags.unwrap_or_default();
        let owner = tags.get("aws:cloudformation:stack-id").cloned().flatten();
        ensure!(
            owner.as_deref() == Some(stack),
            "the function {name} does not belong to the stack"
        );
        let found = answer.configuration.unwrap_or_default();
        Ok(Some(StackFunction {
            arn: found.function_arn.unwrap_or_default(),
            role: found.role.unwrap_or_default(),
        }))
    }
}

pub fn poll_for<T, E>(
    ctx: &Ctx,
    patience: Duration,
    mut attempt: impl FnMut(&Ctx) -> Result<T, E>,
) -> Result<T, E> {
    let ctx = ctx.within(patience);
    let mut last = None;
    loop {
        let error = match attempt(&ctx) {
            Ok(done) => return Ok(done),
            Err(error) => error,
        };
        if ctx.ended() {
            // The end of the wait cut this attempt off.
            return Err(last.unwrap_or(error));
        }
        if ctx.pause(Duration::from_millis(100)).is_err() {
            return Err(error);
        }
        last = Some(error);
    }
}

/// The form of a question to CloudFormation about a stack or a change set.
pub fn asked(action: &str, stack: &str, pairs: &[(&str, &str)]) -> Form {
    let mut form = crate::stacks::question(action, stack);
    if stack.is_empty() {
        form.remove("StackName");
    }
    for (name, value) in pairs.iter().filter(|(_, value)| !value.is_empty()) {
        form.set(*name, *value);
    }
    form
}
