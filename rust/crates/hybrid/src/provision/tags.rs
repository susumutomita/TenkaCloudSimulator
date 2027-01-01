//! The tags that a resource gets.
use super::{
    value::{Fields, is_computed},
    values::Values,
};
use std::collections::BTreeMap;
use tenka_sim_rules::cfn::Value;

/// Tags can have a value that only CloudFormation knows.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Tags {
    /// `values` and `open` name every tag.
    pub complete: bool,
    pub values: BTreeMap<String, String>,
    /// The keys of the other tags, in order.
    pub open: Vec<String>,
}

impl Tags {
    /// Whether both are the same tags. Nobody knows that for a value that is open.
    pub fn equal(&self, other: &Self) -> bool {
        self.complete && self == other
    }

    fn states(&self, name: &str) -> bool {
        self.values.contains_key(name) || self.open.iter().any(|open| open == name)
    }

    fn state(&mut self, name: &str, value: Option<String>) {
        match value.filter(|value| !is_dynamic(value)) {
            Some(value) => {
                self.values.insert(name.into(), value);
            }
            None => self.open.push(name.into()),
        }
    }

    /// Adds the tags of the stack and those that CloudFormation sets itself. The ones
    /// of the resource come first.
    pub(super) fn inherit(&mut self, stack: &str, id: &str, tags: &BTreeMap<String, String>) {
        let mut inherited = tags.clone();
        let own = "aws:cloudformation:";
        inherited.insert(format!("{own}stack-name"), stack.into());
        inherited.insert(format!("{own}logical-id"), id.into());
        for (name, value) in inherited {
            if !self.states(&name) {
                self.state(&name, Some(value));
            }
        }
        let id = format!("{own}stack-id");
        if !self.open.contains(&id) {
            self.open.push(id);
        }
        self.open.sort_unstable();
    }
}

/// A text that CloudFormation replaces with a value of another service, such as a
/// parameter or a secret.
pub(super) fn is_dynamic(text: &str) -> bool {
    text.contains("{{resolve:")
}

impl Values {
    /// Reads tags in either form that CloudFormation has: a list of keys and values, or
    /// an object. They are incomplete if a key is unknown.
    pub(super) fn tags(&self, value: &Value) -> Tags {
        self.known_tags(value).unwrap_or_default()
    }

    fn known_tags(&self, value: &Value) -> Option<Tags> {
        let mut tags = Tags {
            complete: true,
            ..Tags::default()
        };
        let settled = self.settle(value)?;
        if !settled.stated {
            return Some(tags);
        }
        match settled.value {
            Value::Array(items) => {
                for item in items {
                    let item = self.settle(item)?;
                    if item.stated {
                        let name = self.text(item.value.at("Key"))?;
                        self.add_tag(&mut tags, &name, item.value.at("Value"))?;
                    }
                }
            }
            list @ Value::Object(members) if !is_computed(list) => {
                for (name, value) in members {
                    self.add_tag(&mut tags, name, value)?;
                }
            }
            _ => return None,
        }
        Some(tags)
    }

    fn add_tag(&self, tags: &mut Tags, name: &str, value: &Value) -> Option<()> {
        // Nobody knows which one of two applies.
        if is_dynamic(name) || tags.states(name) {
            return None;
        }
        tags.state(name, self.text(value));
        Some(())
    }
}
