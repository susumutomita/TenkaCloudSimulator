//! Extra modeled members for shared catalog failures, before service-specific
//! handlers have supplied any resource, quota or configuration detail.
use crate::{Service, raw::Raw, response, value::Failure};
use http::Response;
use std::collections::BTreeMap;

#[cfg(all(test, feature = "all-services"))]
mod tests;

/// Services whose refusals name the modeled members themselves.
const PASSED: &[&str] = &[
    "auditmanager",
    "bedrock-agentcore",
    "connect",
    "continuum",
    "dataexchange",
    "devops-guru",
    "ds-data",
    "ecs",
    "eks",
    "entityresolution",
    "evs",
    "greengrassv2",
    "iot",
    "iotfleetwise",
    "iotsitewise",
    "neptune-graph",
    "networkmanager",
    "notifications",
    "outposts",
    "payment-cryptography",
    "payment-cryptography-data",
    "pinpoint-sms-voice-v2",
    "qbusiness",
    "redshift-data",
    "route53-recovery-cluster",
    "sagemaker-runtime",
    "security-ir",
    "securitylake",
    "storagegateway",
    "transfer",
    "wickr",
    "workspaces",
    "workspaces-instances",
    "workspaces-web",
];

/// The selected exception can differ from the preferred exception in the
/// original failure. Some models distinguish common input errors by the latter.
pub fn error(
    s: &Service,
    _name: &str,
    code: &str,
    status: u16,
    message: &str,
    id: &str,
    failure: &Failure,
) -> Response<Vec<u8>> {
    let model = s.model();
    let service = s.definition().model.as_str();
    let kind = failure.fault.kind.as_str();
    let preferred = failure.code.as_deref().is_some_and(|c| !c.is_empty());
    if kind == "unimplemented" || (kind == "missing" && preferred) {
        return response::error(Some(model), code, status, message, id);
    }
    if service == "timestream-write"
        && code == "RejectedRecordsException"
        && failure.fields.contains_key("RejectedRecords")
    {
        let mut reply =
            response::error_fields(Some(model), code, status, message, &failure.fields, id);
        reply.body_mut().push(b'\n');
        return reply;
    }
    // These two writers use json.Encoder instead of json.Marshal, including
    // its final line feed. Other exceptions from the same services do not.
    let special = match (service, code) {
        ("pcs" | "dsql", "ValidationException") => Some(("reason", "other")),
        ("pcs", "ServiceQuotaExceededException") => Some(("serviceCode", "pcs")),
        _ => None,
    };
    let mut fields = BTreeMap::new();
    // Aurora DSQL names the resource only in the exceptions that model it.
    let named = match service {
        "pcs" => true,
        "dsql" => {
            matches!(code, "ResourceNotFoundException" | "ConflictException")
                && !crate::attach::text(&failure.fields, "resourceId").is_empty()
        }
        _ => false,
    };
    if named
        && let (Some(resource), Some(kind)) = (
            failure.fields.get("resourceId"),
            failure.fields.get("resourceType"),
        )
    {
        fields.insert("resourceId".into(), resource.clone());
        fields.insert("resourceType".into(), kind.clone());
        let mut result = response::error_fields(Some(model), code, status, message, &fields, id);
        result.body_mut().push(b'\n');
        return result;
    }
    if let Some((key, value)) = special {
        let given = failure.fields.get(key).cloned();
        let value = given.unwrap_or_else(|| Raw::String(value.to_owned()));
        fields.insert(key.to_owned(), value);
        let mut result = response::error_fields(Some(model), code, status, message, &fields, id);
        result.body_mut().push(b'\n');
        return result;
    }
    let Some(shape) = model.shapes.get(code) else {
        return response::error(Some(model), code, status, message, id);
    };
    let has = |key: &str| shape.members.contains_key(key);
    let mut set = |key: &str, value: &str| {
        fields.insert(key.to_owned(), Raw::String(value.to_owned()));
    };
    let validation = kind == "validation";
    let shared = validation && !preferred;
    match service {
        "workspaces-instances" if code == "ValidationException" => set(
            "Reason",
            if validation {
                "FIELD_VALIDATION_FAILED"
            } else {
                "OTHER"
            },
        ),
        "arc-zonal-shift" if matches!(kind, "validation" | "token") => {
            if let Some(reason) = zonal_reason(message) {
                set("reason", reason);
            }
        }
        "evs" | "odb" | "repostspace" | "vpc-lattice" => {
            if has("reason") {
                set(
                    "reason",
                    if shared {
                        "fieldValidationFailed"
                    } else {
                        "other"
                    },
                );
            }
            if service == "vpc-lattice" && has("serviceCode") {
                set("serviceCode", service);
            }
        }
        "ebs" | "rbin" => {
            if let Some(reason) = storage_reason(service, code, kind) {
                set("Reason", reason);
            }
        }
        "bedrock-agentcore" if has("reason") => set("reason", "FieldValidationFailed"),
        "efs" if has("ErrorCode") => set("ErrorCode", code),
        "nova-act" => {
            for (key, value) in [
                ("reason", "FieldValidationFailed"),
                ("serviceCode", service),
                ("quotaCode", "simulator-limit"),
            ] {
                if shape.required.iter().any(|k| k == key) {
                    set(key, value);
                }
            }
        }
        "qbusiness" if has("reason") => set("reason", "FIELD_VALIDATION_FAILED"),
        "security-ir" if has("reason") => set(
            "reason",
            if shared {
                "FIELD_VALIDATION_FAILED"
            } else {
                "OTHER"
            },
        ),
        "deadline" => {
            if has("reason") {
                match code {
                    "ValidationException" => set(
                        "reason",
                        if validation {
                            "FIELD_VALIDATION_FAILED"
                        } else {
                            "OTHER"
                        },
                    ),
                    "ConflictException" => set("reason", "CONCURRENT_MODIFICATION"),
                    "ServiceQuotaExceededException" => {
                        set("reason", "SERVICE_QUOTA_EXCEEDED_EXCEPTION")
                    }
                    _ => {}
                }
            }
            if code == "ServiceQuotaExceededException" {
                set("serviceCode", service);
            }
        }
        _ => {}
    }
    if matches!(
        service,
        "deadline" | "nova-act" | "repostspace" | "vpc-lattice" | "odb" | "security-ir"
    ) || PASSED.contains(&service)
    {
        for (k, v) in &failure.fields {
            if has(k) {
                fields.insert(k.clone(), v.clone());
            }
        }
    }
    let mut reply = response::error_fields(Some(model), code, status, message, &fields, id);
    // The member may quote the code of a user, which no event keeps.
    if service == "bedrock-agentcore" && fields.contains_key("message") {
        let message = crate::history::Recorded(message.to_owned());
        reply.extensions_mut().insert(message);
    }
    reply
}

fn zonal_reason(message: &str) -> Option<&'static str> {
    [
        ("Missing required member", "MissingValue"),
        ("pagination token", "InvalidToken"),
        ("nextToken", "InvalidToken"),
        ("expiresIn", "InvalidExpiresIn"),
        ("status", "InvalidStatus"),
        ("resourceIdentifier", "InvalidResourceIdentifier"),
        ("awayFrom", "InvalidAz"),
    ]
    .into_iter()
    .find_map(|(fragment, reason)| message.contains(fragment).then_some(reason))
}

fn storage_reason(service: &str, code: &str, kind: &str) -> Option<&'static str> {
    Some(match (service, code) {
        ("rbin", _) if kind == "token" => "INVALID_PAGE_TOKEN",
        (_, "ValidationException") => "INVALID_PARAMETER_VALUE",
        ("rbin", "ConflictException") => "INVALID_RULE_STATE",
        ("rbin", "ResourceNotFoundException") => "RULE_NOT_FOUND",
        ("rbin", "ServiceQuotaExceededException") => "SERVICE_QUOTA_EXCEEDED",
        ("ebs", "AccessDeniedException") => "UNAUTHORIZED_ACCOUNT",
        ("ebs", "ResourceNotFoundException") => "SNAPSHOT_NOT_FOUND",
        ("ebs", "ServiceQuotaExceededException") => "DEPENDENCY_SERVICE_QUOTA_EXCEEDED",
        _ => return None,
    })
}
