//! Service-specific checks for SDK catalog inputs. Validate the original
//! envelope before the generic JSON decoder collapses duplicate keys.
use crate::{
    form::MAX_REQUEST_BYTES,
    model::{Model, Shape},
    raw::{Fault, bounded_json},
    route::{credential_service, header},
    spec::Service,
};
use http::Request;
use serde_json::Value;
mod json;
mod media;
pub use json::unique_group_json;
pub use media::is_media;
#[cfg(test)]
mod tests;

const SCALING: &str = "application-autoscaling";

/// After resolution of JSON POST / and before region selection.
pub fn headers(service: &Service, r: &Request<Vec<u8>>) -> Result<(), Fault> {
    if service.definition().model == SCALING {
        scaling(r)
    } else {
        Ok(())
    }
}

fn scaling(r: &Request<Vec<u8>>) -> Result<(), Fault> {
    for name in [
        "authorization",
        "content-type",
        "x-amz-target",
        "x-simulator-service",
        "x-simulator-region",
        "x-simulator-principal",
        "x-amz-security-token",
    ] {
        if r.headers().get_all(name).iter().nth(1).is_some() {
            return Err(Fault::invalid(
                "Ambiguous Application Auto Scaling request header.",
            ));
        }
    }
    if !media::valid(header(r, "content-type"))
        || r.headers().contains_key("content-encoding")
        || r.uri().query().is_some()
        || r.uri().path() != "/"
    {
        return Err(Fault::invalid(
            "Expected AWS JSON 1.1 on the unqualified regional root.",
        ));
    }
    let hint = header(r, "x-simulator-service");
    if !hint.is_empty() && hint != SCALING {
        return Err(Fault::invalid(
            "The selected service does not match Application Auto Scaling.",
        ));
    }
    let sig = header(r, "authorization");
    if !sig.is_empty()
        && (!sig.starts_with("AWS4-HMAC-SHA256 ") || credential_service(r) != SCALING)
    {
        return Err(Fault::invalid(
            "Use the application-autoscaling signing scope.",
        ));
    }
    Ok(())
}

pub fn carries_blob(model: &Model, input: Option<&Shape>) -> bool {
    matches!(model.metadata.protocol.as_str(), "json" | "rest-json")
        && input.is_some_and(|shape| {
            shape.payload.as_deref().is_none_or(str::is_empty) && holds_blob(model, shape, 0)
        })
}

fn holds_blob(model: &Model, shape: &Shape, depth: usize) -> bool {
    shape.members.values().any(|m| {
        model.shapes.get(&m.shape).is_some_and(|child| {
            child.kind == "blob" || depth < 4 && holds_blob(model, child, depth + 1)
        })
    })
}

fn unique(service: &str, name: &str) -> bool {
    matches!(service, "cloudcontrol" | SCALING)
        || service == "resource-groups"
            && matches!(
                name,
                "CreateGroup" | "GetGroupQuery" | "UpdateGroupQuery" | "ListGroupResources"
            )
}

/// After form::read enforces the operation-specific byte limit.
pub fn body(
    service: &Service,
    name: &str,
    spec: &Value,
    r: &Request<Vec<u8>>,
) -> Result<(), Fault> {
    let id = &service.definition().model;
    let bytes = r.body();
    if id == "bedrock"
        && spec.get("Resource").and_then(Value::as_str) == Some("foundationModel")
        && (r.uri().query().is_some_and(|v| !v.is_empty()) || !bytes.is_empty())
    {
        return Err(Fault::invalid(
            "Local foundation model catalog reads do not accept filters, query parameters or a body.",
        ));
    }
    if unique(id, name) && !unique_group_json(bytes) {
        return Err(Fault::invalid(
            "Expected one JSON request without duplicate fields.",
        ));
    }
    if id == "sesv2" && name == "SendEmail" {
        json::message(bytes)?;
    }
    if bytes.len() > MAX_REQUEST_BYTES {
        let model = service.model();
        let input = model
            .operations
            .get(name)
            .and_then(|op| op.input.as_ref())
            .and_then(|s| model.shapes.get(s));
        if carries_blob(model, input) && !bounded_json(bytes) {
            return Err(Fault::invalid(
                "Request structure exceeds the simulator's bounded nesting or size.",
            ));
        }
    }
    Ok(())
}
