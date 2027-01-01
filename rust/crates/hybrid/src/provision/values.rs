//! Evaluates parts of a template before the stack exists.
use super::{
    constant::constant,
    template::Template,
    value::{Fields, NO_VALUE, attribute_of, is, is_computed, is_null, items, string},
};
use std::{cell::RefCell, collections::BTreeMap, sync::Arc};
use tenka_sim_rules::cfn::{Object, Value};

/// Knows the parameters of a request and their defaults. A value that depends on a
/// resource, an import or an earlier version of the stack stays unknown. It sees the
/// template as it was when it was made.
#[derive(Clone)]
pub struct Values {
    pub(super) document: Arc<Object>,
    pub(super) region: String,
    parameters: BTreeMap<String, String>,
    /// Of resources, by logical ID.
    pub(super) arns: Option<BTreeMap<String, String>>,
    /// The texts of the parameters in the request.
    pub(super) given: BTreeMap<String, String>,
    /// The parameters whose text is unknown.
    pub(super) kept: Vec<String>,
    /// The results so far. One without a result is still on its way.
    conditions: RefCell<BTreeMap<String, Option<bool>>>,
}

impl Template {
    /// The values for one request. `given` holds the parameters whose value the request
    /// states, and `kept` those that keep their previous value.
    pub fn values(&self, given: &BTreeMap<String, String>, kept: &[String]) -> Values {
        let mut parameters = BTreeMap::new();
        for (name, declaration) in self.document.at("Parameters").fields() {
            // The text of these parameters is not the value that Ref returns.
            let kind = declaration.at("Type").text();
            if kept.contains(name)
                || kind == "CommaDelimitedList"
                || kind.starts_with("List<")
                || kind.starts_with("AWS::SSM::Parameter::Value<")
            {
                continue;
            }
            let text = given.get(name).cloned();
            if let Some(text) = text.or_else(|| scalar(declaration.at("Default"))) {
                parameters.insert(name.clone(), text);
            }
        }
        Values {
            document: self.document.clone(),
            region: self.region.clone(),
            parameters,
            arns: None,
            given: given.clone(),
            kept: kept.into(),
            conditions: RefCell::default(),
        }
    }
}

/// The text of a constant as CloudFormation compares it.
fn scalar(value: &Value) -> Option<String> {
    match value {
        Value::String(text) | Value::Number(text) => Some(text.clone()),
        Value::Bool(value) => Some(value.to_string()),
        _ => None,
    }
}

/// What applies after the conditions of a template.
pub(super) struct Settled<'a> {
    pub value: &'a Value,
    /// False if the template removes the value.
    pub stated: bool,
}

impl Values {
    /// Adds the account of the stack.
    pub fn in_account(mut self, account: &str) -> Self {
        self.parameters
            .insert("AWS::AccountId".into(), account.into());
        self.conditions.take(); // They can depend on it.
        self
    }

    pub(super) fn resource(&self, id: &str) -> &Value {
        self.document.at("Resources").at(id)
    }

    /// Evaluates a value that is a string in the end.
    pub(super) fn text(&self, value: &Value) -> Option<String> {
        if let Some(text) = scalar(value).or_else(|| constant(value, &self.region)) {
            return Some(text);
        }
        let call = value.object().filter(|call| call.len() == 1)?;
        if let Some(name) = string(call.at("Ref")) {
            return self.parameters.get(name).cloned();
        }
        if let Some(branch) = self.branch(value) {
            return self.text(branch);
        }
        if let Some(source) = string(call.at("Fn::Sub")) {
            return self.substitute(source);
        }
        let [Value::String(separator), Value::Array(parts)] = items(call.at("Fn::Join")) else {
            return None;
        };
        let texts: Option<Vec<_>> = parts.iter().map(|part| self.text(part)).collect();
        Some(texts?.join(separator))
    }

    fn substitute(&self, mut source: &str) -> Option<String> {
        let mut result = String::new();
        while let Some((before, rest)) = source.split_once("${") {
            result.push_str(before);
            let (name, after) = rest.split_once('}')?;
            result.push_str(&self.text(&super::value::reference(name))?);
            source = after;
        }
        result.push_str(source);
        Some(result)
    }

    /// The part of an Fn::If that applies.
    pub(super) fn branch<'a>(&self, call: &'a Value) -> Option<&'a Value> {
        let [name, holds, fails] = items(call.at("Fn::If")) else {
            return None;
        };
        let result = self.condition(name.text())?;
        Some(if result { holds } else { fails })
    }

    /// Evaluates a named condition of the template, once. CloudFormation refuses a
    /// circular condition. It stays unknown here.
    pub(super) fn condition(&self, name: &str) -> Option<bool> {
        let definition = self.document.at("Conditions").fields().get(name)?;
        if let Some(result) = self.conditions.borrow().get(name) {
            return *result;
        }
        self.conditions.borrow_mut().insert(name.into(), None);
        let result = self.decide(definition);
        self.conditions.borrow_mut().insert(name.into(), result);
        result
    }

    fn decide(&self, value: &Value) -> Option<bool> {
        let call = value.object().filter(|call| call.len() == 1)?;
        if let Some(name) = string(call.at("Condition")) {
            return self.condition(name);
        }
        let (function, arguments) = call.iter().next()?;
        match (function.as_str(), items(arguments)) {
            ("Fn::Equals", [left, right]) => Some(self.text(left)? == self.text(right)?),
            ("Fn::Not", [argument]) => self.decide(argument).map(|holds| !holds),
            ("Fn::And" | "Fn::Or", arguments) => {
                // One part can decide even if another part is unknown.
                let decisive = function == "Fn::Or";
                let mut known = !arguments.is_empty();
                for argument in arguments {
                    match self.decide(argument) {
                        Some(part) if part == decisive => return Some(decisive),
                        part => known &= part.is_some(),
                    }
                }
                known.then_some(!decisive)
            }
            _ => None,
        }
    }

    /// A value with the results of its functions, as far as they are known. The other
    /// functions stay.
    pub(super) fn fixed(&self, value: &Value) -> Value {
        let left = |value: &Value| is(value.at("Ref"), NO_VALUE);
        match value {
            Value::Array(items) => {
                let items = items.iter().map(|item| self.fixed(item));
                Value::Array(items.filter(|item| !left(item)).collect())
            }
            Value::Object(members) => {
                if let Some(branch) = self.branch(value) {
                    return self.fixed(branch);
                }
                let (id, attribute) = attribute_of(value);
                let arn = self.arns.as_ref().and_then(|arns| arns.get(id));
                if let Some(arn) = arn.filter(|arn| attribute == "Arn" && !arn.is_empty()) {
                    return Value::String(arn.clone());
                }
                if is_computed(value) {
                    return self
                        .text(value)
                        .map_or_else(|| value.clone(), Value::String);
                }
                let members = members.iter();
                let members = members.map(|(name, item)| (name.clone(), self.fixed(item)));
                Value::Object(members.filter(|(_, item)| !left(item)).collect())
            }
            _ => value.clone(),
        }
    }

    /// Follows the conditions of a template to the value that applies. There is none if
    /// a condition is unknown.
    pub(super) fn settle<'a>(&self, mut value: &'a Value) -> Option<Settled<'a>> {
        loop {
            let call = value.fields();
            if !call.contains_key("Fn::If") || call.len() != 1 {
                let stated = !is_null(value) && !is(call.at("Ref"), NO_VALUE);
                return Some(Settled { value, stated });
            }
            value = self.branch(value)?;
        }
    }
}
