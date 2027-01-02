//! The variables `#{namespace.key}` in the configuration of an action.
use super::Action;
use regex::{Captures, Regex};
use serde_json::Value;
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::LazyLock,
};

pub const EXECUTION: &str = "codepipeline";
pub const EXECUTION_ID: &str = "PipelineExecutionId";

static REFERENCE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"#\{([A-Za-z0-9@_-]+)\.([^#{}]+)\}").expect("constant pattern"));

/// Every variable must come from an action that ends before this one starts.
pub(super) fn check(action: &Action, namespaces: &BTreeSet<String>) -> Result<(), String> {
    let name = &action.name;
    for (key, value) in &action.config {
        for found in REFERENCE.captures_iter(value) {
            if (&found[1], &found[2]) != (EXECUTION, EXECUTION_ID)
                && !namespaces.contains(&found[1])
            {
                return Err(format!(
                    "action {name} references the variable {} in {key}, which no earlier action provides.",
                    &found[0]
                ));
            }
        }
        if REFERENCE.replace_all(value, "").contains("#{") {
            return Err(format!(
                "action {name} has a variable reference in {key} that is not #{{namespace.key}}."
            ));
        }
    }
    Ok(())
}

/// Replace the variables of a configuration by the values of their namespaces.
/// An earlier action can end without one, which is then the error.
pub fn resolve(
    config: &BTreeMap<String, String>,
    variables: &BTreeMap<String, Value>,
) -> (BTreeMap<String, String>, Option<String>) {
    let mut missing = None;
    let resolved = config
        .iter()
        .map(|(key, value)| {
            let value = REFERENCE.replace_all(value, |found: &Captures<'_>| {
                let value = variables
                    .get(&found[1])
                    .and_then(|space| space[&found[2]].as_str());
                if value.is_none() {
                    missing.get_or_insert_with(|| found[0].to_owned());
                }
                value.unwrap_or_default().to_owned()
            });
            (key.clone(), value.into_owned())
        })
        .collect();
    (resolved, missing)
}
