//! What the emulator tells about a stack and its change sets.
use crate::{
    clock::Ctx,
    emulator::Emulator,
    form::Form,
    stacks::{at, question, text_at, unknown_to_stacks, xml},
};
use anyhow::{Context, Result};
use roxmltree::Node;
use std::collections::BTreeMap;

/// The state of a stack that has no resources yet.
pub const AWAITS_CHANGE_SET: &str = "REVIEW_IN_PROGRESS";

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Stack {
    pub id: String,
    pub status: String,
    pub changed: String,
    pub role: String,
    /// The parameters with the values that CloudFormation shows.
    pub values: BTreeMap<String, String>,
    /// Those whose value it hides.
    pub hidden: Vec<String>,
    pub tags: BTreeMap<String, String>,
}

impl Stack {
    fn of(node: Node<'_, '_>) -> Self {
        let pairs = |path: &str, key: &str, value: &str| {
            let members = at(node, path).into_iter();
            let pair = |one| (text_at(one, key), text_at(one, value));
            members.map(pair).collect::<Vec<_>>()
        };
        let parameters = pairs("Parameters>member", "ParameterKey", "ParameterValue");
        let (hidden, shown): (Vec<_>, Vec<_>) = parameters
            .into_iter()
            .partition(|(_, value)| value == "****");
        Self {
            id: text_at(node, "StackId"),
            status: text_at(node, "StackStatus"),
            changed: text_at(node, "LastUpdatedTime"),
            role: text_at(node, "RoleARN"),
            values: shown.into_iter().collect(),
            hidden: hidden.into_iter().map(|(name, _)| name).collect(),
            tags: pairs("Tags>member", "Key", "Value").into_iter().collect(),
        }
    }

    pub fn moves(&self) -> bool {
        self.status.ends_with("_IN_PROGRESS") && self.status != AWAITS_CHANGE_SET
    }

    /// Reads a stack. One that does not exist is no error.
    pub fn read(emulator: &Emulator, ctx: &Ctx, region: &str, stack: &str) -> Result<Option<Self>> {
        let question = question("DescribeStacks", stack);
        let (data, status) = emulator.query(ctx, region, "cloudformation", &question)?;
        if unknown_to_stacks(&question, status, &data) {
            return Ok(None);
        }
        let only = |root: Node<'_, '_>| match at(root, "DescribeStacksResult>Stacks>member")[..] {
            [one] => Some(Self::of(one)),
            _ => None,
        };
        let found = (status == 200).then(|| xml(&data, only).ok().flatten());
        found
            .flatten()
            .filter(|stack| !stack.status.is_empty() && !stack.id.is_empty())
            .map(Some)
            .with_context(|| format!("cannot read the stack {stack} (HTTP {status})"))
    }
}

/// A change set that does not exist is no answer. The emulator tells its caller.
fn about_change_set<T>(
    emulator: &Emulator,
    ctx: &Ctx,
    region: &str,
    action: &str,
    (stack, change_set): (&str, &str),
    read: impl FnOnce(Node<'_, '_>) -> T,
) -> Result<Option<T>> {
    let mut form = question(action, stack);
    form.set("ChangeSetName", change_set);
    if stack.is_empty() {
        form.remove("StackName");
    }
    let (data, status) = emulator.query(ctx, region, "cloudformation", &form)?;
    if unknown_to_stacks(&form, status, &data) {
        return Ok(None);
    }
    let answer = (status == 200).then(|| xml(&data, read).ok()).flatten();
    let unread = || format!("cannot read the change set of the stack {stack} (HTTP {status})");
    answer.map(Some).with_context(unread)
}

/// The ID of a change set, and its stack with the values that it gives.
pub fn change_set(
    emulator: &Emulator,
    ctx: &Ctx,
    region: &str,
    stack: &str,
    name: &str,
) -> Result<Option<(String, Stack)>> {
    let place = (stack, name);
    about_change_set(emulator, ctx, region, "DescribeChangeSet", place, |root| {
        let result = at(root, "DescribeChangeSetResult").pop();
        let read = |result| (text_at(result, "ChangeSetId"), Stack::of(result));
        result.map(read).unwrap_or_default()
    })
}

/// The template of a change set.
pub fn change_set_template(
    emulator: &Emulator,
    ctx: &Ctx,
    region: &str,
    form: &Form,
) -> Result<String> {
    let place = (form.get("StackName"), form.get("ChangeSetName"));
    let read = |root: Node<'_, '_>| text_at(root, "GetTemplateResult>TemplateBody");
    about_change_set(emulator, ctx, region, "GetTemplate", place, read)?
        .context("the AWS Emulator lacks it")
}
