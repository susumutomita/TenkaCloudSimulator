//! A statement of a policy as far as the review of its conditions needs it.
use super::verbs::{Kind, Operations, operations_of};
use crate::{
    provision::json::{Html, Json, folded},
    roles::policy::{Document, Name, members, names, text},
};
use anyhow::{Context, Result};
use std::collections::{BTreeMap, BTreeSet};

/// The element that names the resources of a statement.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub enum Field {
    NotResource,
    Resource,
}

impl Field {
    pub fn name(self) -> &'static str {
        match self {
            Self::NotResource => "NotResource",
            Self::Resource => "Resource",
        }
    }
}

/// The JSON text that names every resource.
pub const ALL: &str = r#""*""#;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Statement {
    pub allow: bool,
    /// None if the statement names the actions that it leaves out.
    pub actions: Vec<String>,
    /// Those actions.
    pub except: Vec<String>,
    pub field: Field,
    /// The JSON text of that element.
    pub resources: String,
    /// The JSON text of the conditions.
    pub condition: Option<String>,
    /// The condition keys, also those in variables, in lower case.
    pub keys: BTreeSet<String>,
    /// The keys in the variables of the resources.
    pub variables: BTreeSet<String>,
    /// A policy of an old version has the text of a variable, which stands for itself
    /// there. The emulator would replace it.
    pub literal: bool,
}

/// The one action of IAM that the emulator checks for CloudFormation without its
/// context.
pub const PASS_ROLE: &str = "iam:PassRole";

/// Whether one of the patterns covers an action.
pub fn names_action(patterns: &[String], action: &str) -> bool {
    Name::Action.covered(patterns, action)
}

/// Whether one of the patterns covers every text with a start. This is so if it covers
/// the start alone and also with a long rest: only an asterisk can take the rest then.
pub fn covers_all(name: Name, patterns: &[String], start: &str) -> bool {
    let long = format!("{start}{}", "\u{1}".repeat(start.len() + 1));
    patterns.iter().any(|pattern| {
        let pattern = std::slice::from_ref(pattern);
        name.covered(pattern, start) && name.covered(pattern, &long)
    })
}

/// The condition keys in the variables of a text, each up to a default value or its
/// end, which it can lack. A few variables are only characters.
fn keys_in(text: &str, keys: &mut BTreeSet<String>) {
    let mut rest = text;
    while let Some((_, after)) = rest.split_once("${") {
        let end = after.find(['}', ',']).unwrap_or(after.len());
        let key = after[..end].trim();
        if end > 0 && !["*", "?", "$"].contains(&key) {
            keys.insert(key.to_lowercase());
        }
        rest = &after[end..];
    }
}

/// Whether a text has a variable with a default value, such as ${aws:userid, 'a'}.
pub fn has_default(text: &str) -> bool {
    text.split("${")
        .skip(1)
        .any(|rest| rest.split('}').next().is_some_and(|one| one.contains(',')))
}

impl Statement {
    /// Reads the statements of a document.
    pub fn read(document: &str) -> Result<Vec<Self>> {
        let Document {
            version,
            statements,
        } = Document::parse(document)?;
        let read = |statement: &Json| {
            let allow = statement.text_field("Effect");
            let actions = names(statement, "Action")?;
            let except = names(statement, "NotAction")?;
            let (allow, terms) = allow
                .zip(conditions(statement))
                .context("cannot read a policy statement")?;
            let (field, resources) = match statement.field("Resource") {
                Some(resources) => (Field::Resource, Some(resources)),
                None => (Field::NotResource, statement.field("NotResource")),
            };
            let resources = resources.map_or(String::new(), |json| text(json, Html::Keep));
            let mut keys = BTreeSet::new();
            keys_in(&resources, &mut keys);
            let variables = keys.clone();
            for (key, value) in terms.values().flatten() {
                keys.insert(key.to_lowercase());
                keys_in(&text(value, Html::Keep), &mut keys);
            }
            Ok(Self {
                allow: allow == "Allow",
                actions,
                except,
                field,
                resources,
                condition: (!terms.is_empty()).then(|| condition_text(&terms)),
                keys,
                variables,
                literal: version != "2012-10-17" && text(statement, Html::Keep).contains("${"),
            })
        };
        statements.iter().map(read).collect()
    }

    /// The emulator evaluates the statement as AWS does. For any other one it lacks the
    /// values of the conditions and variables.
    pub fn plain(&self) -> bool {
        self.condition.is_none() && self.variables.is_empty() && !self.literal
    }

    pub fn names_all(&self) -> bool {
        self.field == Field::Resource && self.resources == ALL
    }

    /// A statement that is about no action of a service.
    pub fn leaves_out(&self, service: &str) -> bool {
        if service == PASS_ROLE {
            return names_action(&self.except, PASS_ROLE);
        }
        covers_all(Name::Action, &self.except, &format!("{service}:"))
    }

    /// The operations of a service that the statement names, and whether these are all
    /// that matter.
    pub fn of(&self, service: &str) -> (Vec<Operations>, bool) {
        if self.leaves_out(service) {
            return (Vec::new(), true);
        }
        let mut complete = !self.actions.is_empty();
        if service == PASS_ROLE {
            let found = names_action(&self.actions, PASS_ROLE).then(|| Operations {
                pattern: PASS_ROLE.into(),
                kinds: [Kind::Pass].into(),
            });
            return (found.into_iter().collect(), complete);
        }
        let mut found = Vec::new();
        for action in &self.actions {
            let (prefix, mut name) = action.split_once(':').unwrap_or((action, ""));
            if action == "*" {
                name = "*";
            } else if prefix.contains(['*', '?']) {
                complete = false;
                continue;
            } else if !folded(prefix, service) {
                continue;
            }
            let (some, all) = operations_of(name);
            complete = complete && all;
            found.extend(some.into_iter().map(|one| Operations {
                pattern: format!("{service}:{}", one.pattern),
                ..one
            }));
        }
        (found, complete)
    }
}

type Terms<'a> = BTreeMap<&'a str, BTreeMap<&'a str, &'a Json>>;

/// The conditions by their operators. None if they have another form.
fn conditions(statement: &Json) -> Option<Terms<'_>> {
    let Json::Object(all) = statement else {
        return matches!(statement, Json::Null).then(Terms::new);
    };
    let mut terms = Terms::new();
    for (_, value) in all.iter().filter(|(name, _)| folded(name, "Condition")) {
        for (operator, tests) in members(Some(value))? {
            terms.insert(operator, members(Some(tests))?);
        }
    }
    Some(terms)
}

/// The text with its members in order.
fn condition_text(terms: &Terms<'_>) -> String {
    let object = |members: Vec<(String, Json)>| Json::Object(members);
    let tests = |tests: &BTreeMap<&str, &Json>| {
        object(
            tests
                .iter()
                .map(|(key, value)| ((*key).to_owned(), (*value).clone()))
                .collect(),
        )
    };
    let all = terms
        .iter()
        .map(|(operator, all)| ((*operator).to_owned(), tests(all)));
    text(&object(all.collect()), Html::Escape)
}
