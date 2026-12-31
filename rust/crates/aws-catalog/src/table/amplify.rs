//! Amplify stores configuration only. Auto-created branches inherit the same limits.
use crate::{
    Service,
    dispatch::Fields,
    raw::{Fault, Raw},
    value::Failure,
};
use serde_json::Value;

pub(super) fn handles(service: &Service, name: &str, spec: &Value) -> bool {
    if service.definition().model != "amplify" || spec["Kind"] != "create" {
        return false;
    }
    let (resource, check) = match name {
        "CreateApp" => ("app", "amplify.CreateApp.check"),
        "CreateBranch" => ("branch", "amplify.CreateBranch.check"),
        _ => return false,
    };
    spec["Resource"] == resource
        && spec["Check"] == check
        && spec.as_object().is_some_and(|fields| {
            fields
                .iter()
                .all(|(key, value)| key == "Check" || !service.is_callback(value))
        })
}

pub(super) fn validate(mut input: &Fields) -> Result<(), Failure> {
    let message = loop {
        if input.contains_key("basicAuthCredentials") {
            break "Basic-auth credentials are not stored by the simulator.";
        }
        if input.get("enableBasicAuth") == Some(&Raw::Bool(true)) {
            break "Basic authentication requires hosting, which the simulator does not provide.";
        }
        match input.get("autoBranchCreationConfig") {
            Some(Raw::Object(nested)) => input = nested,
            _ => return Ok(()),
        }
    };
    Err(Failure {
        fault: Fault::invalid(message),
        code: Some("BadRequestException".into()),
        fields: Fields::new(),
    })
}
