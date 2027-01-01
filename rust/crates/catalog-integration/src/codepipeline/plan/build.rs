//! What a CodeBuild action declares.
use super::Action;
use serde_json::{Value, json};

pub(super) const OPTIONS: &[&str] = &[
    "ProjectName",
    "PrimarySource",
    "BatchEnabled",
    "CombineArtifacts",
    "BuildspecOverride",
    "EnvironmentVariables",
];

pub(super) fn check(action: &Action) -> Result<(), String> {
    let option = |name| action.option(name);
    for name in ["BatchEnabled", "CombineArtifacts"] {
        if !matches!(option(name), "" | "false") {
            return Err(format!(
                "{name} must be false, because batch builds are not simulated"
            ));
        }
    }
    let primary = option("PrimarySource");
    if !primary.is_empty() && !action.inputs.iter().any(|input| input == primary) {
        return Err("PrimarySource must name an input artifact".into());
    }
    if option("ProjectName").is_empty() {
        return Err("ProjectName is required".into());
    }
    if option("BuildspecOverride").starts_with("arn:") {
        return Err("BuildspecOverride cannot name an Amazon S3 object".into());
    }
    variables(option("EnvironmentVariables")).map(drop)
}

/// The `environmentVariablesOverride` of StartBuild, or none without the
/// option. Member names match without regard to case, as the reference reads them.
pub fn variables(text: &str) -> Result<Option<Value>, String> {
    if text.is_empty() {
        return Ok(None);
    }
    let shape = || {
        "EnvironmentVariables must be a JSON array of objects with name, value and type".to_owned()
    };
    let items = match serde_json::from_str(text) {
        Ok(Value::Array(items)) => items,
        Ok(Value::Null) => Vec::new(),
        _ => return Err(shape()),
    };
    let mut variables = Vec::new();
    for item in items {
        let members = match item {
            Value::Object(members) => members,
            Value::Null => Default::default(),
            _ => return Err(shape()),
        };
        let [mut name, mut value, mut kind] = [None, None, None];
        for (key, member) in members {
            let place = match key.to_ascii_lowercase().as_str() {
                "name" => &mut name,
                "value" => &mut value,
                "type" => &mut kind,
                _ => return Err(shape()),
            };
            match member {
                Value::String(text) => *place = Some(text),
                Value::Null => {}
                _ => return Err(shape()),
            }
        }
        let kind = kind
            .filter(|kind| !kind.is_empty())
            .unwrap_or_else(|| "PLAINTEXT".into());
        match (name.filter(|name| !name.is_empty()), value) {
            (Some(name), Some(value))
                if matches!(
                    kind.as_str(),
                    "PLAINTEXT" | "PARAMETER_STORE" | "SECRETS_MANAGER"
                ) =>
            {
                variables.push(json!({"name": name, "value": value, "type": kind}));
            }
            _ => {
                return Err(
                    "each of the EnvironmentVariables needs a name, a value and a known type"
                        .into(),
                );
            }
        }
    }
    Ok(Some(variables.into()))
}
