//! Validate the decoded input before constructing an operation request.
//! Service-specific exceptions here affect protocol errors before IAM. Do
//! not move validation from the operation's own hooks into this stage.
use crate::{
    OperationKind, Route, Service,
    raw::{Fault, Raw},
    value::{self, Canonical, Failure},
};
use std::collections::BTreeMap;
#[cfg(test)]
mod tests;

pub fn input(
    service: &Service,
    name: &str,
    raw: &Raw,
) -> Result<BTreeMap<String, Canonical>, Failure> {
    let model = service.model();
    let id = service.definition().model.as_str();
    let operation = model.operations.get(name).ok_or_else(|| Fault {
        kind: "unimplemented".into(),
        message: format!(
            "The simulator does not implement {} {name}.",
            service.definition().title
        ),
    })?;
    let Raw::Object(fields) = raw else {
        return Err(Fault {
            kind: "serialization".into(),
            message: "Expected one JSON request object.".into(),
        }
        .into());
    };
    if id == "service-quotas" {
        // Elsewhere in the catalog numeric strings are valid wire inputs.
        for key in ["MaxResults", "DesiredValue"] {
            if fields
                .get(key)
                .is_some_and(|v| !matches!(v, Raw::Number(_)))
            {
                return Err(Fault::invalid(format!("{key} must be a JSON number.")).into());
            }
        }
    }
    let Some(shape) = operation.input.as_deref().filter(|s| !s.is_empty()) else {
        if !fields.is_empty() {
            return Err(Fault::invalid("This operation accepts no input members.").into());
        }
        return Ok(BTreeMap::new());
    };
    let mut required = BTreeMap::new();
    if model.metadata.protocol == "ec2" {
        for key in &model.shapes[shape].required {
            required.insert(key.clone(), "MissingParameter".into());
        }
    } else if id == "codecommit"
        && matches!(
            service.route(name),
            Route::Declared {
                kind: OperationKind::Handler,
                ..
            }
        )
    {
        for (key, code) in [
            ("repositoryName", "RepositoryNameRequiredException"),
            ("branchName", "BranchNameRequiredException"),
            ("commitId", "CommitIdRequiredException"),
            ("filePath", "PathRequiredException"),
            ("fileContent", "FileContentRequiredException"),
        ] {
            required.insert(key.to_owned(), code.to_owned());
        }
    }
    match value::decode(model, shape, raw, shape, &required) {
        Ok(Canonical::Object(input)) => Ok(input),
        Ok(_) => Err(Fault {
            kind: "internal".into(),
            message: "Simulator catalog state operation failed.".into(),
        }
        .into()),
        Err(mut failure) => {
            if id == "cloudtrail"
                && name == "LookupEvents"
                && failure.fault.kind == "validation"
                && failure.code.as_deref().is_none_or(str::is_empty)
            {
                failure.code = lookup_code(service, fields).map(str::to_owned);
            }
            if id == "comprehendmedical"
                && matches!(fields.get("Text"), Some(Raw::String(text)) if text.len() > 20_000)
            {
                failure = Failure {
                    fields: Default::default(),
                    fault: Fault::invalid("Text holds more than 20000 bytes."),
                    code: Some("TextSizeLimitExceededException".into()),
                };
            }
            Err(failure)
        }
    }
}

// Only change the exception name. The original shape error supplies the
// diagnostic, even if a different raw field determines its exception.
fn lookup_code(service: &Service, fields: &BTreeMap<String, Raw>) -> Option<&'static str> {
    if let Some(value) = fields.get("MaxResults")
        && !matches!(value, Raw::Number(n) if n.parse::<i64>().is_ok_and(|v| (1..=50).contains(&v)))
    {
        return Some("InvalidMaxResultsException");
    }
    if let Some(value) = fields.get("EventCategory")
        && !matches!(value, Raw::String(s) if s == "insight")
    {
        return Some("InvalidEventCategoryException");
    }
    if let Some(Raw::Array(items)) = fields.get("LookupAttributes") {
        let keys = &service.model().shapes.get("LookupAttributeKey")?.choices;
        for item in items {
            let valid = match item {
                Raw::Object(a) => {
                    matches!(a.get("AttributeKey"), Some(Raw::String(k)) if keys.contains(k))
                        && matches!(a.get("AttributeValue"), Some(Raw::String(v)) if !v.is_empty() && v.chars().count() <= 2000)
                }
                _ => false,
            };
            if !valid {
                return Some("InvalidLookupAttributesException");
            }
        }
    }
    None
}
