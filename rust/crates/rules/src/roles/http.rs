//! AWS Query admission and status for the IAM namespace.
use super::{Error, fields};
use alloc::{collections::BTreeMap, format, string::String};

pub const BODY_LIMIT: usize = 128 << 10;

pub fn matches(service: &[u8], authorization: &str) -> bool {
    service == b"iam" || authorization.contains("/iam/aws4_request")
}

pub fn preflight(
    root_post: bool,
    session: bool,
    authorization: &str,
    size: usize,
) -> Result<(), Error> {
    if !root_post {
        return Err(Error::invalid("Use root POST with IAM Query parameters."));
    }
    if session {
        return Err(Error::new(
            "AccessDenied",
            "Real or session credentials are unsupported.",
        ));
    }
    if !authorization.is_empty()
        && !authorization
            .split_once("Credential=")
            .is_some_and(|(_, tail)| tail.starts_with("TCSIM"))
    {
        return Err(Error::new(
            "AccessDenied",
            "Use unsigned requests or dummy TCSIM credentials.",
        ));
    }
    if size > BODY_LIMIT {
        return Err(Error::new(
            "RequestEntityTooLarge",
            "IAM Query requests are limited to128KiB.",
        ));
    }
    Ok(())
}

// The other three iam_query.go families have their own fields and
// authorization requirements. Leave their dispatch to their handlers.
fn separate_family(action: &str) -> bool {
    matches!(
        action,
        "CreatePolicy"
            | "GetPolicy"
            | "ListPolicies"
            | "DeletePolicy"
            | "CreatePolicyVersion"
            | "GetPolicyVersion"
            | "ListPolicyVersions"
            | "SetDefaultPolicyVersion"
            | "DeletePolicyVersion"
            | "AttachRolePolicy"
            | "DetachRolePolicy"
            | "ListAttachedRolePolicies"
            | "CreateInstanceProfile"
            | "GetInstanceProfile"
            | "ListInstanceProfiles"
            | "DeleteInstanceProfile"
            | "AddRoleToInstanceProfile"
            | "RemoveRoleFromInstanceProfile"
            | "ListInstanceProfilesForRole"
            | "CreateUser"
            | "ListUsers"
            | "CreateAccessKey"
            | "ListAccessKeys"
            | "UpdateAccessKey"
    )
}

pub fn action(params: &BTreeMap<String, String>, duplicate: bool) -> Result<Option<&str>, Error> {
    if !params.get("Version").is_some_and(|s| s == "2010-05-08") {
        return Err(Error::invalid("Use IAM Version2010-05-08."));
    }
    let action = params.get("Action").map(String::as_str).unwrap_or_default();
    let Some(allowed) = fields(action) else {
        if separate_family(action) {
            return Ok(None);
        }
        return Err(Error::new(
            "NotImplemented",
            "Only the declared native role and inline-policy Query operations are implemented.",
        ));
    };
    if duplicate {
        return Err(Error::invalid("Duplicate IAM fields are unsupported."));
    }
    for key in params.keys() {
        if !matches!(key.as_str(), "Action" | "Version") && !allowed.contains(&key.as_str()) {
            return Err(Error::new(
                "NotImplemented",
                format!("Unsupported IAM field: {key}"),
            ));
        }
    }
    Ok(Some(action))
}

pub fn status(code: &str) -> u16 {
    match code {
        "NoSuchEntity" => 404,
        "EntityAlreadyExists" | "DeleteConflict" | "LimitExceeded" => 409,
        "AccessDenied" => 403,
        "NotImplemented" => 501,
        "RequestEntityTooLarge" => 413,
        "ServiceFailure" => 500,
        _ => 400,
    }
}
