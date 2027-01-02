//! Which attributes and resources the functions of a template read.
use super::{
    constant::substitutions,
    template::Template,
    value::{EMPTY, Fields, FieldsMut, attribute_of, is_null, string, words},
};
use std::{collections::BTreeSet, sync::Arc};
use tenka_sim_rules::cfn::{Object, Value};

/// One attribute of a resource.
struct Asked<'a> {
    id: &'a str,
    attribute: &'a str,
}

impl Asked<'_> {
    fn in_text(&self) -> String {
        format!("${{{}.{}}}", self.id, self.attribute)
    }

    fn is_read_by(&self, value: &Value) -> bool {
        match value {
            Value::Array(items) => items.iter().any(|item| self.is_read_by(item)),
            Value::Object(call) => {
                attribute_of(value) == (self.id, self.attribute)
                    || self
                        .template(call.at("Fn::Sub"))
                        .is_some_and(|text| text.contains(&self.in_text()))
                    || call.values().any(|item| self.is_read_by(item))
            }
            _ => false,
        }
    }

    /// The text of Fn::Sub. The call can give the name a value of its own.
    fn template<'a>(&self, sub: &'a Value) -> Option<&'a str> {
        match sub {
            Value::String(text) => Some(text),
            Value::Array(pair) if pair.len() == 2 => {
                let own = pair[1].at(&format!("{}.{}", self.id, self.attribute));
                string(&pair[0]).filter(|_| is_null(own))
            }
            _ => None,
        }
    }

    /// Lets every such call ask the resource `to` instead.
    fn redirect(&self, value: &mut Value, to: &str) {
        let found = attribute_of(value) == (self.id, self.attribute);
        let own = value.object().and_then(|call| {
            let text = self.template(call.at("Fn::Sub"))?;
            let new = format!("${{{to}.{}}}", self.attribute);
            Some(words(text.replace(&self.in_text(), &new)))
        });
        match value {
            Value::Array(items) => {
                for item in items {
                    self.redirect(item, to);
                }
            }
            Value::Object(call) if found => {
                let parts = vec![words(to), words(self.attribute)];
                call.insert("Fn::GetAtt".into(), Value::Array(parts));
            }
            Value::Object(call) => {
                match (call.get_mut("Fn::Sub"), own) {
                    (Some(Value::Array(pair)), Some(text)) => pair[0] = text,
                    (Some(sub), Some(text)) => *sub = text,
                    _ => {}
                }
                for item in call.values_mut() {
                    self.redirect(item, to);
                }
            }
            _ => {}
        }
    }
}

impl Template {
    /// Whether the template asks for this attribute of a resource.
    pub(super) fn reads(&self, id: &str, attribute: &str) -> bool {
        let asked = Asked { id, attribute };
        ["Resources", "Outputs"]
            .iter()
            .any(|section| asked.is_read_by(self.document.at(section)))
    }

    /// Lets every call for this attribute of a resource ask the resource `to` instead.
    pub(super) fn redirect(&mut self, id: &str, attribute: &str, to: &str) {
        let asked = Asked { id, attribute };
        let document = Arc::make_mut(&mut self.document);
        for section in ["Resources", "Outputs"] {
            if let Some(section) = document.at_mut(section) {
                asked.redirect(section, to);
            }
        }
    }
}

/// The names that the functions in a value read, in order.
pub(super) fn references(value: &Value) -> BTreeSet<String> {
    let mut found = BTreeSet::new();
    collect(value, &mut found);
    found
}

fn collect(value: &Value, found: &mut BTreeSet<String>) {
    match value {
        Value::Array(items) => items.iter().for_each(|item| collect(item, found)),
        Value::Object(call) => collect_call(call, found),
        _ => {}
    }
}

pub(super) fn collect_call(call: &Object, found: &mut BTreeSet<String>) {
    found.insert(call.at("Ref").text().to_owned());
    found.insert(attribute_of(call).0.to_owned());
    let (text, own) = match call.at("Fn::Sub") {
        Value::Array(pair) if pair.len() == 2 => (&pair[0], pair[1].fields()),
        text => (text, &EMPTY),
    };
    for (_, name) in substitutions(text.text()).0 {
        if is_null(own.at(name)) {
            let id = name.split_once('.').map_or(name, |(id, _)| id);
            found.insert(id.to_owned());
        }
    }
    call.values().for_each(|item| collect(item, found));
}
