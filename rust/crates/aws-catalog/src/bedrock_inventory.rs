//! Only the two inventory operations, after catalog shape validation.
use super::bedrock_foundation::{Error, Model, Reply, inventory};
use serde_json::{Value, json};
pub fn execute(
    region: &str,
    op: &str,
    input: &Value,
    allow: impl FnOnce(&str, &str) -> bool,
    registry: impl FnOnce() -> Vec<String>,
) -> Result<Value, Error> {
    let fields = input.as_object().ok_or(Error::InvalidInput)?;
    let identifier = match op {
        "ListFoundationModels" if fields.is_empty() => None,
        "GetFoundationModel" if fields.len() == 1 => Some(
            input["modelIdentifier"]
                .as_str()
                .filter(|s| !s.is_empty())
                .ok_or(Error::InvalidInput)?,
        ),
        _ => return Err(Error::InvalidInput),
    };
    let row = |model: Model| json!({"modelId":model.id,"modelArn":model.arn});
    Ok(match inventory(region, identifier, allow, registry)? {
        Reply::Summaries(models) => {
            json!({"modelSummaries":models.into_iter().map(row).collect::<Vec<_>>()})
        }
        Reply::Details(model) => json!({"modelDetails":row(model)}),
    })
}

#[path = "bedrock_guardrail.rs"]
pub mod guardrail;
