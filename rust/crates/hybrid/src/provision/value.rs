//! Reads values of a template as Go does: what is absent, null or of another type
//! has no fields.
use regex::Regex;
use std::sync::LazyLock;
use tenka_sim_rules::cfn::{Object, Value};

pub(super) type Pattern = LazyLock<Regex>;

/// Compiles a pattern of this module. Go's `\s`, `\w` and `\d` know only ASCII, so a
/// pattern states them as such.
pub(super) fn pattern(text: &str) -> Regex {
    Regex::new(text).unwrap()
}

static NULL: Value = Value::Null;
pub(super) static EMPTY: Object = Object::new();

pub(super) trait Fields {
    fn fields(&self) -> &Object;

    /// The value with this name, or null.
    fn at(&self, name: &str) -> &Value {
        self.fields().get(name).unwrap_or(&NULL)
    }
}

impl Fields for Value {
    fn fields(&self) -> &Object {
        self.object().unwrap_or(&EMPTY)
    }
}

impl Fields for Object {
    fn fields(&self) -> &Object {
        self
    }
}

pub(super) trait FieldsMut {
    fn fields_mut(&mut self) -> Option<&mut Object>;

    fn at_mut(&mut self, name: &str) -> Option<&mut Value> {
        self.fields_mut()?.get_mut(name)
    }
}

impl FieldsMut for Value {
    fn fields_mut(&mut self) -> Option<&mut Object> {
        match self {
            Value::Object(members) => Some(members),
            _ => None,
        }
    }
}

impl FieldsMut for Object {
    fn fields_mut(&mut self) -> Option<&mut Object> {
        Some(self)
    }
}

pub(super) fn is_null(value: &Value) -> bool {
    *value == Value::Null
}

/// A text, unlike `Value::text`, which is empty for anything else.
pub(super) fn string(value: &Value) -> Option<&str> {
    match value {
        Value::String(text) => Some(text),
        _ => None,
    }
}

pub(super) fn items(value: &Value) -> &[Value] {
    value.array().unwrap_or_default()
}

pub(super) fn is(value: &Value, text: &str) -> bool {
    string(value) == Some(text)
}

/// Builds an object.
pub(super) fn object<const N: usize>(members: [(&str, Value); N]) -> Value {
    Value::Object(members.map(|(name, value)| (name.to_owned(), value)).into())
}

pub(super) fn words(text: impl Into<String>) -> Value {
    Value::String(text.into())
}

pub(super) fn reference(id: &str) -> Value {
    object([("Ref", words(id))])
}

/// The arguments of Fn::If: a condition and two values.
pub(super) fn conditional(value: &Value) -> Option<&[Value; 3]> {
    let call = value.object().filter(|call| call.len() == 1)?;
    items(call.at("Fn::If")).try_into().ok()
}

fn conditional_mut(value: &mut Value) -> Option<&mut [Value]> {
    conditional(value)?;
    match value.at_mut("Fn::If") {
        Some(Value::Array(arguments)) => Some(arguments),
        _ => None,
    }
}

/// Whether a value, or one of both results of a condition instead, is such a one.
pub(super) fn any_branch<'a>(value: &'a Value, meets: &mut dyn FnMut(&'a Value) -> bool) -> bool {
    let Some([_, holds, fails]) = conditional(value) else {
        return meets(value);
    };
    let first = any_branch(holds, meets);
    any_branch(fails, meets) || first
}

pub(super) fn each_branch(value: &mut Value, visit: &mut dyn FnMut(&mut Value)) {
    if let Some([_, holds, fails]) = conditional_mut(value) {
        each_branch(holds, visit);
        each_branch(fails, visit);
        return;
    }
    visit(value);
}

/// Changes everything that a value can become: both results of a condition and each
/// item of a list, instead of the condition and the list.
pub(super) fn results(value: &mut Value, change: &mut dyn FnMut(&mut Value)) {
    if let Some([_, holds, fails]) = conditional_mut(value) {
        results(holds, change);
        results(fails, change);
    } else if let Value::Array(items) = value {
        for item in items {
            results(item, change);
        }
    } else {
        change(value);
    }
}

/// Visits the items of a list, or the one item that stands for a list.
pub(super) fn each_item<'a>(value: &'a Value, visit: &mut dyn FnMut(&'a Value)) {
    if let Some([_, holds, fails]) = conditional(value) {
        each_item(holds, visit);
        each_item(fails, visit);
    } else if let Value::Array(items) = value {
        items.iter().for_each(|item| each_item(item, visit));
    } else {
        visit(value);
    }
}

/// The two parts of a Fn::GetAtt call. Each is empty if the value has none.
pub(super) fn attribute_of(value: &impl Fields) -> (&str, &str) {
    match value.at("Fn::GetAtt") {
        Value::String(text) => text.split_once('.').unwrap_or((text, "")),
        Value::Array(parts) if parts.len() == 2 => (parts[0].text(), parts[1].text()),
        _ => ("", ""),
    }
}

/// A call of a template function.
pub(super) fn is_computed(value: &Value) -> bool {
    let call = value.fields();
    call.len() == 1
        && call
            .keys()
            .all(|name| name == "Ref" || name.starts_with("Fn::"))
}

/// Takes the place of a property that a template leaves out.
pub(super) const NO_VALUE: &str = "AWS::NoValue";

/// A property that a template leaves out, whatever its conditions are.
pub(super) fn is_absent(value: &Value) -> bool {
    !any_branch(value, &mut |value| {
        !is_null(value) && !is(value.at("Ref"), NO_VALUE)
    })
}

/// Whether a value uses a template function.
pub(super) fn calls(value: &Value, function: &str) -> bool {
    match value {
        Value::Array(items) => items.iter().any(|item| calls(item, function)),
        Value::Object(members) => members_call(members, function),
        _ => false,
    }
}

pub(super) fn members_call(members: &Object, function: &str) -> bool {
    members
        .iter()
        .any(|(name, item)| name == function || calls(item, function))
}
