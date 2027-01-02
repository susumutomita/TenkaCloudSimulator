//! What a request says about its stack besides the template.
use crate::form::Form;
use std::collections::BTreeMap;

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct StackInput {
    /// The parameters whose value the request states.
    pub given: BTreeMap<String, String>,
    /// The parameters that keep their value.
    pub kept: Vec<String>,
    /// The stack can exist.
    pub update: bool,
}

/// Whether a request has a template for a stack that can exist.
pub fn updates_stack(form: &Form) -> bool {
    match form.get("Action") {
        "UpdateStack" => true,
        "CreateChangeSet" => form.get("ChangeSetType") != "CREATE",
        _ => false,
    }
}

impl StackInput {
    pub fn of(form: &Form) -> Self {
        let mut input = Self {
            update: updates_stack(form),
            ..Self::default()
        };
        for (field, _) in form.iter() {
            let Some(member) = field
                .strip_suffix(".ParameterKey")
                .filter(|member| member.starts_with("Parameters.member."))
            else {
                continue;
            };
            let name = form.get(field).to_owned();
            if form.get(&format!("{member}.UsePreviousValue")) == "true" {
                input.kept.push(name);
            } else {
                let value = form.get(&format!("{member}.ParameterValue"));
                input.given.insert(name, value.into());
            }
        }
        input
    }
}

#[test]
fn a_parameter_is_stated_or_keeps_its_value() {
    let form = Form::of([
        ("Action", "CreateChangeSet"),
        ("Parameters.member.1.ParameterKey", "Size"),
        ("Parameters.member.1.ParameterValue", "3"),
        ("Parameters.member.2.ParameterKey", "Secret"),
        ("Parameters.member.2.UsePreviousValue", "true"),
    ]);
    let input = StackInput::of(&form);
    assert!(input.update && input.kept == ["Secret"]);
    assert_eq!(input.given["Size"], "3");
}
