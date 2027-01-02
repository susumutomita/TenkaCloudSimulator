//! One stack while an operation changes it.
use super::{Look, Reports, Work, open};
use crate::{
    clock::Ctx,
    form::Form,
    provision::template_size,
    resources::Unfinished,
    stacks::{StackResource, at, question, text_at, unknown_to_stacks, xml},
};
use anyhow::{Result, anyhow, ensure};
use roxmltree::Node;
use std::{collections::BTreeSet, fmt, sync::Arc};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

/// The calls that change a stack.
pub(super) const CALLS: [&str; 6] = [
    "CreateStack",
    "UpdateStack",
    "DeleteStack",
    "ExecuteChangeSet",
    "RollbackStack",
    "ContinueUpdateRollback",
];

pub(super) struct Watched {
    reports: Arc<Reports>,
    region: String,
    stack: String,
    change: String,
    /// Set once this is the only one that watches the stack.
    id: String,
    /// The resources in the template of a new stack.
    total: usize,
    reason: String,
}

/// What DescribeStacks tells about a stack.
#[derive(Debug, Default)]
struct Stack {
    id: String,
    name: String,
    status: String,
    updated: Option<OffsetDateTime>,
}

struct Resource {
    line: StackResource,
    changed: Option<OffsetDateTime>,
}

#[derive(Debug)]
struct NoStack;

impl fmt::Display for NoStack {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("the AWS Emulator has no such stack")
    }
}

impl std::error::Error for NoStack {}

fn unread() -> anyhow::Error {
    anyhow!("the AWS Emulator gave an answer that cannot be read")
}

/// A time that the emulator leaves out is none, and another text is an error.
fn time_at(node: Node<'_, '_>, path: &str) -> Result<Option<OffsetDateTime>> {
    match text_at(node, path).trim() {
        "" => Ok(None),
        text => Ok(Some(OffsetDateTime::parse(text, &Rfc3339)?)),
    }
}

/// Counts the resources that an operation has finished, and names one that it waits
/// for.
fn describe(stack: &Stack, resources: &[Resource], total: usize) -> String {
    let (mut finished, mut waiting) = (0, Vec::new());
    for resource in resources {
        let status = resource.line.status.as_str();
        let stale = || {
            stack.status.starts_with("DELETE_") != status.starts_with("DELETE_")
                || stack.status.starts_with("UPDATE_") && resource.changed < stack.updated
        };
        if status.ends_with("_IN_PROGRESS") {
            waiting.push(&resource.line);
        } else if !stale() && status.ends_with("_COMPLETE") {
            finished += 1;
        }
    }
    let mut text = stack.status.clone();
    let total = total.max(resources.len());
    if stack.status.starts_with("UPDATE_") {
        text += &format!(", {finished} resources changed");
    } else if total > 0 {
        text += &format!(", {finished} of {total} resources");
    }
    if let Some(first) = waiting.first() {
        text += &format!(", waits for {} ({})", first.logical, first.kind);
    }
    if waiting.len() > 1 {
        text += &format!(" and {} more", waiting.len() - 1);
    }
    text
}

impl Watched {
    pub(super) fn new(reports: &Arc<Reports>, region: &str, form: &Form) -> Self {
        Self {
            reports: reports.clone(),
            region: region.into(),
            stack: form.get("StackName").into(),
            change: form.get("ChangeSetName").into(),
            id: String::new(),
            total: 0,
            reason: String::new(),
        }
    }

    fn ask<T>(
        &self,
        ctx: &Ctx,
        question: &Form,
        read: impl FnOnce(Node<'_, '_>) -> Result<T>,
    ) -> Result<T> {
        let emulator = &self.reports.emulator;
        let (data, status) = emulator.query(ctx, &self.region, "cloudformation", question)?;
        if unknown_to_stacks(question, status, &data) {
            return Err(NoStack.into());
        }
        ensure!(status == 200, unread());
        xml(&data, read).map_err(|_| unread())?
    }

    fn stack(&self, ctx: &Ctx) -> Result<Stack> {
        let question = question("DescribeStacks", &self.stack);
        let mut stacks = self.ask(ctx, &question, |root| {
            at(root, "DescribeStacksResult>Stacks>member")
                .into_iter()
                .map(|member| {
                    Ok(Stack {
                        id: text_at(member, "StackId"),
                        name: text_at(member, "StackName"),
                        status: text_at(member, "StackStatus"),
                        updated: time_at(member, "LastUpdatedTime")?,
                    })
                })
                .collect::<Result<Vec<_>>>()
        })?;
        match stacks.pop() {
            Some(stack) if stacks.is_empty() && !stack.id.is_empty() => Ok(stack),
            _ => Err(unread()),
        }
    }

    /// What Tenka still has to do for a stack of which the emulator has finished its
    /// part, and whether this is the end. The text is empty without such a part.
    fn own_part(&self, ctx: &Ctx, id: &str, name: &str) -> Result<(String, bool)> {
        let Some(parts) = &self.reports.parts else {
            return Ok((String::new(), true));
        };
        let view = parts.read(ctx)?;
        Ok(match view.unfinished(&self.region, id, name) {
            None => (String::new(), true),
            Some(Unfinished { failed: true }) => (
                "INCOMPLETE, because a part of it remains in the simulator. Delete the stack again"
                    .into(),
                true,
            ),
            Some(Unfinished { failed: false }) => (
                "INCOMPLETE, waits for the part that the simulator makes".into(),
                false,
            ),
        })
    }

    /// Lets the next operation have a report of its own.
    fn leave(&self) {
        open(&self.reports.stacks).remove(&self.id);
    }

    /// Says what a stack does, or how its operation ended.
    fn describe(&mut self, ctx: &Ctx, stack: &Stack, done: bool) -> Result<String> {
        let failed = stack.status.contains("ROLLBACK") || stack.status.ends_with("_FAILED");
        if failed && self.reason.is_empty() {
            self.reason = self.first_failure(ctx);
        }
        if done || failed {
            return Ok(format!("{}{}", stack.status, self.reason));
        }
        let resources = self.resources(ctx)?;
        if self.total == 0 && stack.status == "CREATE_IN_PROGRESS" {
            self.total = self.template_size(ctx);
        }
        Ok(describe(stack, &resources, self.total))
    }

    fn resources(&self, ctx: &Ctx) -> Result<Vec<Resource>> {
        let mut question = question("ListStackResources", &self.stack);
        let (mut all, mut seen) = (Vec::new(), BTreeSet::new());
        loop {
            let next = self.ask(ctx, &question, |root| {
                let rows = "ListStackResourcesResult>StackResourceSummaries>member";
                for member in at(root, rows) {
                    all.push(Resource {
                        line: StackResource::of(member),
                        changed: time_at(member, "LastUpdatedTimestamp")?,
                    });
                }
                Ok(text_at(root, "ListStackResourcesResult>NextToken"))
            })?;
            if next.is_empty() || !seen.insert(next.clone()) {
                return Ok(all);
            }
            question.set("NextToken", next);
        }
    }

    /// Counts the resources of the template, also those that a condition leaves out.
    /// It is 0 if the template cannot be read.
    fn template_size(&self, ctx: &Ctx) -> usize {
        let question = question("GetTemplate", &self.stack);
        let body = |root: Node<'_, '_>| Ok(text_at(root, "GetTemplateResult>TemplateBody"));
        let text = self.ask(ctx, &question, body);
        text.map_or(0, |text| template_size(text.as_bytes()))
    }

    /// Explains why the present operation of the stack failed. The later failures are
    /// mostly resources that CloudFormation cancelled because of it.
    fn first_failure(&self, ctx: &Ctx) -> String {
        let mut question = question("DescribeStackEvents", &self.stack);
        let (mut reason, mut seen) = (String::new(), BTreeSet::new());
        loop {
            let page = self.ask(ctx, &question, |root| {
                let rows = at(root, "DescribeStackEventsResult>StackEvents>member");
                let rows = rows.into_iter();
                let rows: Vec<_> = rows
                    .map(|row| (StackResource::of(row), text_at(row, "ResourceStatusReason")))
                    .collect();
                Ok((rows, text_at(root, "DescribeStackEventsResult>NextToken")))
            });
            let Ok((events, next)) = page else {
                return reason;
            };
            // The newest one comes first.
            for (event, why) in events {
                let own = event.physical == self.id;
                let began = ["CREATE", "UPDATE", "DELETE"].into_iter();
                let mut began = began.map(|verb| format!("{verb}_IN_PROGRESS"));
                if own && began.any(|status| status == event.status) {
                    return reason;
                }
                if !own && event.status.ends_with("_FAILED") && !why.contains("cancelled") {
                    let (logical, kind) = (event.logical, event.kind);
                    reason = format!(", because {logical} ({kind}) failed: {why}");
                }
            }
            if next.is_empty() || !seen.insert(next.clone()) {
                return reason;
            }
            question.set("NextToken", next);
        }
    }

    fn title(&self, name: &str) -> String {
        format!("Stack {name} ({})", self.region)
    }
}

impl Work for Watched {
    fn look(&mut self, ctx: &Ctx) -> Result<Look> {
        if self.stack.is_empty() {
            // The ARN of a change set does not name the stack.
            let question = Form::of([
                ("Action", "DescribeChangeSet"),
                ("Version", "2010-05-15"),
                ("ChangeSetName", &self.change),
            ]);
            let id = |root: Node<'_, '_>| Ok(text_at(root, "DescribeChangeSetResult>StackId"));
            let stack = self.ask(ctx, &question, id)?;
            ensure!(!stack.is_empty(), unread());
            self.stack = stack;
        }
        let stack = match self.stack(ctx) {
            Err(error) if error.is::<NoStack>() => {
                // A short deletion ends before the first look, which knows only the name.
                let (mut text, done) = self.own_part(ctx, &self.id, &self.stack)?;
                if text.is_empty() {
                    text = "does not exist now".into();
                }
                if done {
                    self.leave();
                }
                let name = self.title(&self.stack);
                return Ok(Look { name, text, done });
            }
            stack => stack?,
        };
        if self.id.is_empty() {
            if !open(&self.reports.stacks).insert(stack.id.clone()) {
                // Somebody else tells about this operation, too.
                return Ok(Look {
                    done: true,
                    ..Look::default()
                });
            }
            // A deleted stack has only its ID.
            (self.id, self.stack) = (stack.id.clone(), stack.id.clone());
        }
        let mut done = !stack.status.ends_with("_IN_PROGRESS");
        let mut text = String::new();
        if done {
            (text, done) = self.own_part(ctx, &stack.id, &stack.name)?;
        }
        if done {
            self.leave();
        }
        if text.is_empty() {
            text = self.describe(ctx, &stack, done)?;
        }
        let name = self.title(&stack.name);
        Ok(Look { name, text, done })
    }

    fn lost(&mut self) {
        self.leave();
    }
}

#[test]
fn a_stack_tells_what_is_finished_and_what_it_waits_for() {
    let hour =
        |hour| Some(time::macros::datetime!(2026-01-01 0:00 UTC) + time::Duration::hours(hour));
    let row = |status: &str, changed| Resource {
        line: StackResource {
            logical: "Role".into(),
            kind: "AWS::IAM::Role".into(),
            status: status.into(),
            ..StackResource::default()
        },
        changed: hour(changed),
    };
    let stack = |status: &str| Stack {
        status: status.into(),
        updated: hour(1),
        ..Stack::default()
    };
    let rows = [
        row("CREATE_COMPLETE", 0),
        row("UPDATE_COMPLETE", 2),
        row("UPDATE_IN_PROGRESS", 2),
        row("DELETE_IN_PROGRESS", 2),
        row("DELETE_COMPLETE", 2),
    ];
    let waits = ", waits for Role (AWS::IAM::Role)";
    for (status, rows, total, told) in [
        (
            "CREATE_IN_PROGRESS",
            &rows[..1],
            3,
            ", 1 of 3 resources".to_owned(),
        ),
        (
            "CREATE_IN_PROGRESS",
            &rows[..3],
            3,
            format!(", 2 of 3 resources{waits}"),
        ),
        ("CREATE_IN_PROGRESS", &[], 0, String::new()),
        (
            "UPDATE_IN_PROGRESS",
            &rows[..4],
            0,
            format!(", 1 resources changed{waits} and 1 more"),
        ),
        (
            "DELETE_IN_PROGRESS",
            &rows[..],
            0,
            format!(", 1 of 5 resources{waits} and 1 more"),
        ),
    ] {
        assert_eq!(
            describe(&stack(status), rows, total),
            format!("{status}{told}")
        );
    }
}
