//! Values that the emulator cannot read or run.
use super::{
    layers::{load_compat, needed_layer},
    record_name::spell_record,
    template::Template,
    types::*,
    value::{
        Fields, FieldsMut, Pattern, any_branch, attribute_of, each_branch, is, is_computed,
        is_null, object, pattern, reference, results, words,
    },
};
use std::{
    borrow::Cow,
    collections::{BTreeMap, BTreeSet},
    sync::LazyLock,
};
use tenka_sim_rules::cfn::{Object, Value};

impl Template {
    /// Rewrites values that the emulator cannot read or run, and reports any change:
    ///   - Booleans and numbers in an identity provider's details become text, which is
    ///     what Cognito stores.
    ///   - Node.js and Python functions load a layer from `layers`, which maps each name
    ///     that `compat_layers` returned to the ARN of the published layer.
    ///   - A bucket policy names a CloudFront origin access identity by its ARN. The
    ///     emulator denies its canonical user when the policy also has a Deny.
    ///   - A permission for API Gateway accepts any value of a path parameter. The
    ///     emulator compares it with the path of the request, not of the route.
    ///   - A record set gets a spelling of its name that no other one has.
    pub fn adapt(&mut self, selected: &[&str], layers: &BTreeMap<String, String>) -> bool {
        let mut changed = false;
        let identities: BTreeSet<_> = self
            .selected(&[ORIGIN_IDENTITY])
            .into_iter()
            .map(|(id, _)| id)
            .collect();
        for (id, kind) in self.selected(selected) {
            let Some(properties) = self.properties_mut(&id) else {
                continue;
            };
            changed |= match kind {
                PROVIDER => spell_details(properties),
                FUNCTION => layers
                    .get(needed_layer(properties))
                    .is_some_and(|layer| !layer.is_empty() && load_compat(properties, layer)),
                BUCKET_POLICY => name_identities(properties, &identities),
                PERMISSION => open_parameters(properties),
                RECORD => spell_record(properties),
                _ => false,
            };
        }
        changed
    }
}

fn spell_details(properties: &mut Object) -> bool {
    let mut changed = false;
    let Some(details) = properties.at_mut("ProviderDetails") else {
        return false;
    };
    each_branch(details, &mut |details| {
        if is_computed(details) {
            return;
        }
        for value in details.fields_mut().into_iter().flatten() {
            results(value.1, &mut |value| {
                let text = match value {
                    Value::Bool(value) => value.to_string(),
                    Value::Number(text) => text.clone(),
                    _ => return,
                };
                *value = Value::String(text);
                changed = true;
            });
        }
    });
    changed
}

/// Replaces the canonical user of an origin access identity of the same template. AWS
/// treats both forms as the same principal.
fn name_identities(properties: &mut Object, identities: &BTreeSet<String>) -> bool {
    let mut changed = false;
    let mut name = |principal: &mut Value| {
        let (id, attribute) = attribute_of(principal.at("CanonicalUser"));
        if principal.fields().len() != 1
            || attribute != "S3CanonicalUserId"
            || !identities.contains(id)
        {
            return;
        }
        let user = "arn:aws:iam::cloudfront:user/CloudFront Origin Access Identity ";
        let parts = Value::Array(vec![words(user), reference(id)]);
        let arn = object([("Fn::Join", Value::Array(vec![words(""), parts]))]);
        *principal = object([("AWS", arn)]);
        changed = true;
    };
    if let Some(document) = properties.at_mut("PolicyDocument") {
        each_branch(document, &mut |document| {
            let Some(statement) = document.at_mut("Statement") else {
                return;
            };
            results(statement, &mut |statement| {
                if let Some(principal) = statement.at_mut("Principal") {
                    each_branch(principal, &mut name);
                }
            });
        });
    }
    changed
}

fn open_parameters(properties: &mut Object) -> bool {
    let mut changed = false;
    if is(properties.at("Principal"), "apigateway.amazonaws.com")
        && let Some(source) = properties.at_mut("SourceArn")
    {
        results(source, &mut |value| any_parameter(value, &mut changed));
    }
    changed
}

/// A part `{name}` or `{name+}` of a path. It also finds `${name}`, which belongs to
/// Fn::Sub, and a dynamic reference `{{resolve:...}}`. Both stay.
static PATH_PARAMETER: Pattern = LazyLock::new(|| pattern(r"\{\{[^{}]*\}\}|\$?\{[^{}]+\}"));

fn open_text(text: &mut String, changed: &mut bool) {
    let opened = PATH_PARAMETER.replace_all(text, |found: &regex::Captures| {
        let name = &found[0];
        if name.starts_with('$') || name.starts_with("{{") {
            name.to_owned()
        } else {
            "*".into()
        }
    });
    if let Cow::Owned(opened) = opened
        && opened != *text
    {
        *text = opened;
        *changed = true;
    }
}

/// Changes only text that becomes a part of the result. Another function than Fn::Join
/// and Fn::Sub can read its arguments in any way.
fn any_parameter(value: &mut Value, changed: &mut bool) {
    if let Value::String(text) = value {
        return open_text(text, changed);
    }
    let Some(call) = value.fields_mut().filter(|call| call.len() == 1) else {
        return;
    };
    match call.iter_mut().next() {
        Some((name, Value::Array(join))) if name == "Fn::Join" && join.len() == 2 => {
            results(&mut join[1], &mut |value| any_parameter(value, changed));
            // The separator stands between two parts.
            let between = any_branch(&join[1], &mut |parts| {
                parts.array().is_none_or(|parts| parts.len() > 1)
            });
            if between {
                any_parameter(&mut join[0], changed);
            }
        }
        Some((name, Value::String(text))) if name == "Fn::Sub" => open_text(text, changed),
        Some((name, Value::Array(pair))) if name == "Fn::Sub" && pair.len() == 2 => {
            any_parameter(&mut pair[0], changed);
            for (_, value) in pair[1].fields_mut().into_iter().flatten() {
                results(value, &mut |value| any_parameter(value, changed));
            }
        }
        _ => {}
    }
}

/// A property that a template can leave out or leave empty. Only the emulator
/// evaluates a condition or a function, so `NO_VALUE` counts wherever the value has it.
pub(super) fn is_omittable(value: &Value) -> bool {
    any_branch(value, &mut |value| match value {
        Value::Null => true,
        Value::String(text) => text.is_empty(),
        Value::Array(items) => items.is_empty() || items.iter().any(is_omittable),
        _ => printed(value).contains(super::value::NO_VALUE),
    })
}

/// How Go's `fmt.Sprint` shows a value.
pub(super) fn printed(value: &Value) -> String {
    match value {
        Value::Null => "<nil>".into(),
        Value::Bool(value) => value.to_string(),
        Value::Number(text) | Value::String(text) => text.clone(),
        Value::Array(items) => {
            let items: Vec<_> = items.iter().map(printed).collect();
            format!("[{}]", items.join(" "))
        }
        Value::Object(members) => {
            let members = members.iter();
            let members: Vec<_> = members
                .map(|(name, value)| format!("{name}:{}", printed(value)))
                .collect();
            format!("map[{}]", members.join(" "))
        }
    }
}

/// A pool whose template states a whole MFA policy, or the end of it, whatever its
/// conditions are. An update of any other pool can reset the policy.
pub(super) fn decides_mfa(properties: &Object) -> bool {
    let mode = properties.at("MfaConfiguration");
    is(mode, "OFF") || !is_omittable(mode) && !is_omittable(properties.at("EnabledMfas"))
}

/// A bucket deployment that leaves its files when it ends, which is the default. The
/// function takes the text "True" for false.
pub(super) fn retains(properties: &Object) -> bool {
    let value = properties.at("RetainOnDelete");
    super::value::is_absent(value) || *value == Value::Bool(true) || is(value, "true")
}

/// Whether the template states this property, even if only under a condition.
pub(super) fn states(properties: &Object, name: &str) -> bool {
    !is_null(properties.at(name))
}
