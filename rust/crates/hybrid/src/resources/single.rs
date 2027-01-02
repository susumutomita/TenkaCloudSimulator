//! What the console shows of one stack and of one log stream.
use super::{
    Refused, Resources,
    call::{Source, list, member, no_list, other_resource, refused_with, rows, text},
    gone,
    identity::{epoch_time, stack_region},
    refused,
};
use crate::{
    form::Form,
    stacks::{at, text_at},
};
use anyhow::{Result, bail, ensure};
use http::StatusCode;
use roxmltree::Node;
use serde_json::{Value, json};
use std::{collections::BTreeSet, time::Duration};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

const LOG_EVENTS: &str = "log-events";
const STACK_EVENTS: &str = "stack-events";
const STACK_RESOURCES: &str = "stack-resources";
const STACK_OUTPUTS: &str = "stack-outputs";

const MOST: usize = 1000;
/// How long a read of one stack waits for a request that changes a stack. The console
/// asks again soon, and shows the rest until then.
const WAIT: Duration = Duration::from_secs(1);

/// The service of a read of a single resource.
pub fn service_of(name: &str) -> Option<&'static str> {
    match name {
        LOG_EVENTS => Some("logs"),
        STACK_EVENTS | STACK_RESOURCES | STACK_OUTPUTS => Some("cloudformation"),
        _ => None,
    }
}

/// An event or a resource of a stack.
#[derive(Clone, Debug, Default, PartialEq)]
struct Row {
    id: String,
    logical: String,
    physical: String,
    kind: String,
    status: String,
    reason: String,
    time: String,
}

impl Row {
    fn of(node: Node<'_, '_>) -> Self {
        let time = text_at(node, "Timestamp");
        Self {
            id: text_at(node, "EventId"),
            logical: text_at(node, "LogicalResourceId"),
            physical: text_at(node, "PhysicalResourceId"),
            kind: text_at(node, "ResourceType"),
            status: text_at(node, "ResourceStatus"),
            reason: text_at(node, "ResourceStatusReason"),
            time: if time.is_empty() {
                text_at(node, "LastUpdatedTimestamp")
            } else {
                time
            },
        }
    }

    /// Whether Tenka put the resource into the template to make another one work.
    /// CloudFormation has no such row. A failed one explains the failure.
    fn aid(&self) -> bool {
        self.kind.starts_with("Custom::Tenka") && !self.status.ends_with("_FAILED")
    }

    fn at(&self) -> Option<OffsetDateTime> {
        OffsetDateTime::parse(&self.time, &Rfc3339).ok()
    }

    fn item(&self) -> Value {
        let mut item = json!({
            "logical": self.logical, "physical": self.physical, "type": self.kind,
            "status": self.status, "reason": self.reason, "time": self.time,
        });
        if !self.id.is_empty() {
            item["id"] = self.id.as_str().into();
        }
        item
    }
}

/// The rows of Tenka among those of the emulator. A stack is not complete while the
/// part of Tenka is missing. Events have the newest one first.
fn joined(mut rows: Vec<Row>, own: Option<Vec<Row>>, stack: &str, events: bool) -> Vec<Row> {
    if events && own.is_none() {
        rows.retain(|row| row.physical != stack || row.status != "CREATE_COMPLETE");
    }
    let own = own.unwrap_or_default();
    let mixed = events && !own.is_empty();
    rows.extend(own);
    if mixed {
        rows.sort_by_key(|row| std::cmp::Reverse(row.at()));
    }
    rows
}

impl Resources {
    pub(super) fn single(
        &self,
        source: &Source<'_>,
        name: &str,
        region: &str,
        query: &Form,
    ) -> Result<Value, Refused> {
        if name == LOG_EVENTS {
            return log_events(source, region, query);
        }
        let stack = query.get("stack");
        let rest = stack.split_once(":stack/").map_or("", |(_, rest)| rest);
        let title = rest.split('/').next().unwrap_or_default();
        if query.all("stack").len() != 1 || stack_region(stack, title) != region {
            return refused(
                StatusCode::BAD_REQUEST,
                "Name one stack of this Region by its ID.",
            );
        }
        let read = match name {
            STACK_OUTPUTS => self
                .outputs(source, region, stack, title)
                .map(|(items, partial)| (items, false, partial)),
            _ => self.rows(source, name == STACK_EVENTS, region, stack, title),
        };
        let (items, truncated, partial) = absent(
            read,
            "ValidationError",
            "The AWS Emulator has no such stack.",
        )?;
        Ok(json!({
            "Service": name, "Region": region, "Items": items,
            "Truncated": truncated, "Partial": partial,
        }))
    }

    /// The events of a stack or its resources, whether some are left out, and whether
    /// the part of Tenka is missing or cannot be read now.
    fn rows(
        &self,
        source: &Source<'_>,
        events: bool,
        region: &str,
        stack: &str,
        title: &str,
    ) -> Result<(Vec<Value>, bool, bool)> {
        let (operation, path) = if events {
            ("DescribeStackEvents", "StackEvents")
        } else {
            ("ListStackResources", "StackResourceSummaries")
        };
        let (mut all, mut token, mut truncated) = (Vec::<Row>::new(), String::new(), false);
        let (mut tokens, mut known) = (BTreeSet::new(), BTreeSet::new());
        loop {
            let mut page = vec![("StackName", stack)];
            if !token.is_empty() {
                page.push(("NextToken", &token));
            }
            let (part, next) = source.query("cloudformation", operation, &page, |root| {
                let result = format!("{operation}Result");
                let nodes = rows(root, &format!("{result}>{path}"), "member")?;
                let part: Vec<Row> = nodes.into_iter().map(Row::of).collect();
                let named = |row: &Row| !row.logical.is_empty() && !row.status.is_empty();
                ensure!(part.iter().all(named), no_list());
                Ok((part, text_at(root, &format!("{result}>NextToken"))))
            })?;
            // An event that arrives between two pages moves the others.
            all.extend(
                part.into_iter()
                    .filter(|row| row.id.is_empty() || known.insert(row.id.clone())),
            );
            if all.len() >= MOST {
                truncated = all.len() > MOST || !next.is_empty();
                all.truncate(MOST);
                break;
            }
            if next.is_empty() {
                break;
            }
            if !tokens.insert(next.clone()) {
                bail!("the AWS Emulator repeated a page token");
            }
            token = next;
        }
        let own = self.own_part(source, region, stack, title);
        let partial = own.is_none();
        let own = own.map(|part| {
            let rows = part.rows.into_iter();
            rows.map(|row| Row {
                id: row.id,
                logical: row.logical,
                physical: row.physical,
                kind: row.kind,
                status: "CREATE_COMPLETE".into(),
                reason: String::new(),
                time: row.time,
            })
            .collect()
        });
        let rows = joined(all, own, stack, events);
        let items = rows.iter().filter(|row| !row.aid()).map(Row::item);
        Ok((items.collect(), truncated, partial))
    }

    fn outputs(
        &self,
        source: &Source<'_>,
        region: &str,
        stack: &str,
        title: &str,
    ) -> Result<(Vec<Value>, bool)> {
        let page = [("StackName", stack)];
        let mut items = source.query("cloudformation", "DescribeStacks", &page, |root| {
            let stacks = at(root, "DescribeStacksResult>Stacks>member");
            let [only] = stacks[..] else {
                return Err(other_resource());
            };
            ensure!(text_at(only, "StackId") == stack, other_resource());
            let outputs = at(only, "Outputs>member").into_iter().map(|output| {
                json!({
                    "key": text_at(output, "OutputKey"),
                    "value": text_at(output, "OutputValue"),
                    "description": text_at(output, "Description"),
                    "export": text_at(output, "ExportName"),
                })
            });
            Ok(outputs.collect::<Vec<_>>())
        })?;
        let own = self.own_part(source, region, stack, title);
        let partial = own.is_none();
        for (key, value) in own.unwrap_or_default().outputs {
            items.push(json!({"key": key, "value": value, "description": "", "export": ""}));
        }
        Ok((items, partial))
    }

    /// What Tenka adds to a stack. Nothing while it is missing, or while another request
    /// holds the stacks.
    fn own_part(
        &self,
        source: &Source<'_>,
        region: &str,
        stack: &str,
        title: &str,
    ) -> Option<super::OwnPart> {
        let Some(parts) = &self.parts else {
            return Some(super::OwnPart::default());
        };
        let view = parts.read(&source.ctx.within(WAIT)).ok()?;
        if view.unfinished(region, stack, title).is_some() {
            return None;
        }
        Some(view.part(region, stack).unwrap_or_default())
    }
}

/// Tells an absent resource from a failure.
fn absent<T>(read: Result<T>, code: &str, message: &str) -> Result<T, Refused> {
    read.map_err(|error| {
        if refused_with(&error, code) {
            Refused(StatusCode::NOT_FOUND, message.into())
        } else {
            gone(&error)
        }
    })
}

/// The last events of a stream, the oldest one first.
fn log_events(source: &Source<'_>, region: &str, query: &Form) -> Result<Value, Refused> {
    let only = |name: &str| query.all(name).len() == 1 && !query.get(name).is_empty();
    if !only("group") || !only("stream") {
        return refused(
            StatusCode::BAD_REQUEST,
            "Name one log group and one log stream.",
        );
    }
    let input = json!({
        "logGroupName": query.get("group"), "logStreamName": query.get("stream"),
        "limit": MOST, "startFromHead": false,
    });
    let read = || -> Result<Vec<Value>> {
        let answer = source.json("logs", "GetLogEvents", &input)?;
        let events = list(&answer, "events")?.iter();
        events
            .map(|event| {
                let at = member(event, "timestamp").map_or(Some(0), Value::as_i64);
                let at = at.ok_or_else(no_list)?;
                let time = epoch_time(at as f64 / 1000.0);
                Ok(json!({"time": time, "message": text(event, "message")?}))
            })
            .collect()
    };
    let items = absent(
        read(),
        "ResourceNotFoundException",
        "The AWS Emulator has no such log stream.",
    )?;
    let truncated = items.len() >= MOST;
    Ok(json!({"Service": LOG_EVENTS, "Region": region, "Items": items, "Truncated": truncated}))
}

#[test]
fn a_stack_is_complete_only_with_the_part_of_tenka() {
    let row = |logical: &str, time: &str| Row {
        logical: logical.into(),
        physical: logical.into(),
        status: "CREATE_COMPLETE".into(),
        time: time.into(),
        ..Row::default()
    };
    let names =
        |rows: Vec<Row>| -> Vec<String> { rows.into_iter().map(|row| row.logical).collect() };
    let rows = || {
        vec![
            row("stack", "2026-01-01T00:00:03Z"),
            row("a", "2026-01-01T00:00:01Z"),
        ]
    };
    let own = vec![row("own", "2026-01-01T00:00:02.5Z")];
    assert_eq!(names(joined(rows(), None, "stack", true)), ["a"]);
    assert_eq!(names(joined(rows(), None, "stack", false)), ["stack", "a"]);
    assert_eq!(
        names(joined(rows(), Some(own.clone()), "stack", true)),
        ["stack", "own", "a"]
    );
    assert_eq!(
        names(joined(rows(), Some(own), "stack", false)),
        ["stack", "a", "own"]
    );
    let aid = Row {
        kind: "Custom::TenkaBuild".into(),
        ..row("aid", "")
    };
    assert!(aid.aid() && !row("a", "").aid());
}
