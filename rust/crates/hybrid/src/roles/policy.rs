//! Policy documents as Go's JSON reader sees them: the last of two equal keys
//! counts, and a list with one text can be the text alone.
use super::grants::matches;
use crate::provision::json::{self, Html, Json, fold, write_string};
use anyhow::{Context, Result};
use std::collections::BTreeMap;

pub type Members<'a> = BTreeMap<&'a str, &'a Json>;

/// The members of an object with their exact names. A null is an empty one.
pub fn members(json: Option<&Json>) -> Option<Members<'_>> {
    match json? {
        Json::Null => Some(Members::new()),
        Json::Object(members) => Some(members.iter().map(|(k, v)| (k.as_str(), v)).collect()),
        _ => None,
    }
}

/// A text or a list of texts.
pub fn texts(json: &Json) -> Option<Vec<&str>> {
    let text = |json| match json {
        &Json::Null => Some(""),
        Json::String(text) => Some(text.as_str()),
        _ => None,
    };
    match json {
        Json::Array(items) => items.iter().map(text).collect(),
        one => Some(vec![text(one)?]),
    }
}

/// The text of a value, whose members keep their order.
pub fn text(json: &Json, html: Html) -> String {
    fn write(json: &Json, html: Html, out: &mut String) {
        match json {
            Json::Null => out.push_str("null"),
            Json::Bool(value) => out.push_str(if *value { "true" } else { "false" }),
            Json::Number(text) => out.push_str(text),
            Json::String(text) => write_string(text, html, out),
            Json::Array(items) => {
                let mut comma = "[";
                for item in items {
                    out.push_str(comma);
                    write(item, html, out);
                    comma = ",";
                }
                out.push_str(if items.is_empty() { "[]" } else { "]" });
            }
            Json::Object(members) => {
                let mut comma = "{";
                for (name, value) in members {
                    out.push_str(comma);
                    write_string(name, html, out);
                    out.push(':');
                    write(value, html, out);
                    comma = ",";
                }
                out.push_str(if members.is_empty() { "{}" } else { "}" });
            }
        }
    }
    let mut out = String::new();
    write(json, html, &mut out);
    out
}

/// The version of a policy document and its statements. One statement needs no list.
pub struct Document {
    pub version: String,
    pub statements: Vec<Json>,
}

impl Document {
    pub fn parse(source: &str) -> Result<Self> {
        let read = || {
            let policy = json::parse(source.as_bytes())?.json;
            let version = policy.text_field("Version")?;
            let statements = match policy.field("Statement")? {
                Json::Null => Vec::new(),
                Json::Array(items) => items.clone(),
                one => vec![one.clone()],
            };
            Some(Self {
                version,
                statements,
            })
        };
        read().context("cannot read a policy document")
    }
}

/// The texts in an element of a statement, or none without the element.
pub fn names(statement: &Json, element: &str) -> Result<Vec<String>> {
    let object = matches!(statement, Json::Null | Json::Object(_));
    let found = match statement.field(element) {
        None => object.then(Vec::new),
        Some(list) => texts(list),
    };
    let found = found.context("cannot read a policy statement")?;
    Ok(found.into_iter().map(str::to_owned).collect())
}

/// How IAM compares a name. It ignores the case of an action, but not of a resource.
#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Name {
    Action,
    Resource,
}

impl Name {
    fn chars(self, text: &str) -> Vec<char> {
        match self {
            Self::Action => text.chars().map(fold).collect(),
            Self::Resource => text.chars().collect(),
        }
    }

    /// Whether one of the patterns covers the name.
    pub fn covered(self, patterns: &[String], name: &str) -> bool {
        let name = self.chars(name);
        patterns
            .iter()
            .any(|pattern| matches(&self.chars(pattern), &name, '*', '?'))
    }

    /// Whether a statement for only some names, or for all except some, covers one
    /// of the names.
    pub fn applies<S: AsRef<str>>(self, only: &[String], except: &[String], names: &[S]) -> bool {
        names.iter().map(AsRef::as_ref).any(|name| {
            (only.is_empty() || self.covered(only, name)) && !self.covered(except, name)
        })
    }
}

/// A policy document with the statements that can apply to the action on one of the
/// resources, or nothing if there are none.
pub fn applicable_statements(
    document: &str,
    action: &str,
    resources: &[String],
) -> Result<Option<String>> {
    let Document {
        version,
        statements,
    } = Document::parse(document)?;
    let mut kept = Vec::new();
    for statement in statements {
        let read = |element| names(&statement, element);
        let (actions, other_actions) = (read("Action")?, read("NotAction")?);
        let (only, except) = (read("Resource")?, read("NotResource")?);
        // Only IAM knows what a policy variable stands for.
        let variable = only.iter().chain(&except).any(|one| one.contains("${"));
        if Name::Action.applies(&actions, &other_actions, &[action])
            && (variable || Name::Resource.applies(&only, &except, resources))
        {
            kept.push(statement);
        }
    }
    if kept.is_empty() {
        return Ok(None);
    }
    let mut policy = Vec::new();
    if !version.is_empty() {
        policy.push(("Version".to_owned(), Json::String(version)));
    }
    policy.push(("Statement".to_owned(), Json::Array(kept)));
    Ok(Some(text(&Json::Object(policy), Html::Escape)))
}
