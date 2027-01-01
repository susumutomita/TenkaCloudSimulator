//! The topic rules of AWS IoT. Whatever the engine cannot do is refused when a
//! rule is stored and not when a message arrives.
pub(crate) mod actions;
pub(crate) mod queue;
pub(crate) mod run;
mod sql;

use super::{named, refuse};
use actions::{KINDS, Scene};
use rusqlite::Transaction;
use sql::{Statement, V2015, V2016};
use tenka_sim_aws_catalog::{
    attach::{Attachment, Checked, Hook, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    raw::Raw,
    references::Result,
    store::{Error::Database, Row},
    value::Failure,
};

pub(super) const HOOKS: &[Attachment] = &[
    ("iot.CreateTopicRule.check", Hook::Check(check)),
    ("iot.CreateTopicRule.record", Hook::Stored(tags)),
    ("iot.ReplaceTopicRule.check", Hook::Check(check)),
    ("iot.ReplaceTopicRule.merged", Hook::Merged(merged)),
    ("iot.ReplaceTopicRule.record", Hook::Stored(disabled)),
    ("iot.DisableTopicRule.record", Hook::Stored(disabled)),
    (
        "iot.Resources.topicRule.initDocument",
        Hook::Document(pattern),
    ),
];

/// Tags that AWS lets a resource have.
const TAGS: usize = 50;

fn payload(input: &Fields) -> Fields {
    match input.get("topicRulePayload") {
        Some(Raw::Object(rule)) => rule.clone(),
        _ => Fields::new(),
    }
}

/// The actions of a rule with its error action.
fn all_actions(rule: &Fields) -> impl Iterator<Item = &Raw> {
    let actions = match rule.get("actions") {
        Some(Raw::Array(actions)) => &actions[..],
        _ => &[],
    };
    let on_error = rule.get("errorAction").filter(|v| !matches!(v, Raw::Null));
    actions.iter().chain(on_error)
}

/// The version of its SQL. Without one it is the documented default.
fn version(rule: &Fields) -> &str {
    match text(rule, "awsIotSqlVersion") {
        "" => V2015,
        version => version,
    }
}

fn check(input: &mut Fields) -> Checked {
    let rule = payload(input);
    let version = version(&rule);
    if !matches!(version, V2015 | V2016) {
        return Err(refuse(format!(
            "The simulator supports the SQL versions {V2015} and {V2016}."
        )));
    }
    Statement::parse(text(&rule, "sql"), version)
        .map_err(|message| fault("validation", "SqlParseException", message))?;
    for action in all_actions(&rule) {
        let Some((kind, members)) = actions::of(action) else {
            let kinds: Vec<_> = KINDS.iter().map(|kind| kind.member).collect();
            return Err(refuse(format!(
                "An action holds exactly one of the types the simulator runs: {}.",
                kinds.join(", ")
            )));
        };
        kind.check(&members, version)?;
    }
    Ok(())
}

/// Keep the topic filter of the statement, which the list of rules shows and
/// by which messages find the rule.
fn pattern(document: &mut Fields) {
    document.remove("topicPattern");
    let filter = Statement::parse(text(document, "sql"), version(document))
        .map(|statement| statement.filter)
        .unwrap_or_default();
    if !filter.is_empty() {
        document.insert("topicPattern".into(), Raw::String(filter));
    }
}

fn merged(document: &mut Fields, _: &Fields) -> Checked {
    pattern(document);
    Ok(())
}

/// Refuse a new version of a rule whose actions could never reach their
/// targets, and authorize the tags of a new rule.
pub(super) fn preflight(q: &mut Lookup<'_, '_, '_, '_>) -> Result<()> {
    let create = q.call.name == "CreateTopicRule";
    if !create && q.call.name != "ReplaceTopicRule" {
        return Ok(());
    }
    let rule = payload(q.input);
    let scene = Scene {
        region: &q.call.region,
        account: q.env.account,
        rule: "",
        version: version(&rule),
    };
    for action in all_actions(&rule) {
        let action = scene
            .prepare(action, None)
            .ok_or_else(tenka_sim_aws_catalog::authorize::internal)?;
        if let Some(reason) = action.refused {
            return Err(refuse(format!("{}: {reason}", action.kind.member)).into());
        }
    }
    if create && q.input.contains_key("tags") {
        let arn = named(q, "rule", text(q.input, "ruleName"));
        q.auth.action("iot:TagResource", &arn)?;
    }
    Ok(())
}

/// CreateTopicRule takes its tags as the query string of a header.
fn tags(q: &mut Lookup<'_, '_, '_, '_>, _: &Transaction<'_>, row: &mut Row) -> Result<()> {
    let text = text(q.input, "tags");
    if text.is_empty() {
        return Ok(());
    }
    row.tags.clear();
    for pair in text.split('&') {
        let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
        let (Some(name), Some(value)) = (unescaped(name), unescaped(value)) else {
            return Err(unusable_tags().into());
        };
        let fits = (1..=128).contains(&name.chars().count()) && value.chars().count() <= 256;
        if !fits || row.tags.insert(name, value).is_some() {
            return Err(unusable_tags().into());
        }
    }
    if row.tags.len() > TAGS {
        return Err(refuse(format!("At most {TAGS} tags are supported per resource.")).into());
    }
    Ok(())
}

fn unusable_tags() -> Failure {
    refuse(
        "tags must be key1=value1&key2=value2 with unique URL-encoded keys of 1 to 128 and values of up to 256 characters.",
    )
}

/// The text of one part of a query string.
fn unescaped(part: &str) -> Option<String> {
    let mut out = Vec::new();
    let mut bytes = part.bytes();
    while let Some(byte) = bytes.next() {
        out.push(match byte {
            b'+' => b' ',
            b'%' => {
                let mut digit = || char::from(bytes.next()?).to_digit(16);
                (digit()? * 16 + digit()?) as u8
            }
            byte => byte,
        });
    }
    Some(String::from_utf8_lossy(&out).into_owned())
}

/// A rule that is disabled ends the wait of every message for it.
fn disabled(_: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, row: &mut Row) -> Result<()> {
    if row.document.get("ruleDisabled") == Some(&Raw::Bool(true)) {
        tx.execute("DELETE FROM aws_iot_rule_messages WHERE rule=?", [&row.arn])
            .map_err(Database)?;
    }
    Ok(())
}
