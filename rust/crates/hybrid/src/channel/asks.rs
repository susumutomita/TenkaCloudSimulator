//! What a custom resource asks about its stack before it changes anything: whether
//! the stack still waits for it, has the resource and may do it. Lane "types" writes
//! this file; the signatures are the contract with every type.
use super::{Channel, request::CustomRequest};
use crate::{
    clock::Ctx,
    form::Form,
    provision::{Word, new_fault},
    stacks::StackResource,
};
use anyhow::{Result, bail};
use roxmltree::Node;
use std::{collections::BTreeMap, fmt};
use time::OffsetDateTime;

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
pub fn about(
    operation: impl Into<Word>,
    field: impl Into<Word>,
    error: impl Into<anyhow::Error>,
) -> anyhow::Error {
    let error = error.into();
    match error.downcast_ref::<Unproven>() {
        Some(reason) => new_fault(operation, field, reason.0).into(),
        None => error,
    }
}

/// An action on a resource that a stack needs a permission for.
#[derive(Clone, Debug)]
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

    /// The same for several actions. The first one stands for all of them if nobody
    /// can be asked.
    pub fn allow_all(
        &self,
        _ctx: &Ctx,
        _region: &str,
        _request: &CustomRequest,
        _field: &'static str,
        _actions: &[StackAction],
    ) -> Result<()> {
        bail!("allow_all is not ported yet")
    }

    /// Asks CloudFormation. A change set with an ARN needs no stack. `pairs` are more
    /// fields; those without a value are left out. `read` gets the root of the answer
    /// and returns None if the answer lacks something.
    pub fn describe<T>(
        &self,
        _ctx: &Ctx,
        _region: &str,
        _action: &str,
        _stack: &str,
        _pairs: &[(&str, &str)],
        _read: impl FnOnce(Node<'_, '_>) -> Option<T>,
    ) -> Result<T, Unproven> {
        Err(UNREAD) // Lane "types".
    }

    /// Waits for the stack of a request to have a resource with this type and physical
    /// ID.
    pub fn owns(
        &self,
        _ctx: &Ctx,
        _region: &str,
        _request: &CustomRequest,
        _logical: &str,
        _kind: &str,
        _physical: &str,
    ) -> Result<(), Unproven> {
        Err(UNREAD) // Lane "types".
    }

    /// One resource of a stack, or none if the stack has none.
    pub fn listed(
        &self,
        _ctx: &Ctx,
        _region: &str,
        _stack: &str,
        _logical: &str,
    ) -> Result<Option<StackResource>, Unproven> {
        Err(UNREAD) // Lane "types".
    }

    /// Waits until the running operation of the stack is the one that sent the request.
    /// It returns the status of the stack and the start of that operation.
    pub fn asks(
        &self,
        _ctx: &Ctx,
        _region: &str,
        _request: &CustomRequest,
    ) -> Result<(String, OffsetDateTime), Unproven> {
        Err(UNREAD) // Lane "types".
    }

    /// Reads the events of a stack, or those of one operation, the newest one first,
    /// until `next` wants no more. An empty operation means all of them.
    pub fn events(
        &self,
        _ctx: &Ctx,
        _region: &str,
        _stack: &str,
        _operation: &str,
        _next: &mut dyn FnMut(StackEvent) -> bool,
    ) -> Result<(), Unproven> {
        Err(UNREAD) // Lane "types".
    }

    /// Repeats an attempt until it succeeds. It returns the last failure after the
    /// patience of the channel, which also bounds the attempt that still runs.
    pub fn poll<T, E>(&self, ctx: &Ctx, attempt: impl FnMut(&Ctx) -> Result<T, E>) -> Result<T, E> {
        poll_for(ctx, self.times.patience, attempt)
    }

    /// A function of a stack, or none if the function does not exist.
    pub fn stack_function(
        &self,
        _ctx: &Ctx,
        _region: &str,
        _stack: &str,
        _name: &str,
    ) -> Result<Option<StackFunction>> {
        bail!("stack_function is not ported yet")
    }
}

pub fn poll_for<T, E>(
    ctx: &Ctx,
    patience: std::time::Duration,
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
        if ctx.pause(std::time::Duration::from_millis(100)).is_err() {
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
