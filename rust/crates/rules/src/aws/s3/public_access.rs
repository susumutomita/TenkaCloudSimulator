//! Bucket public-access block operation, fields and native audit policy.
use super::{Failure, valid_name};
use alloc::{format, string::String};

pub const SELECTOR: &str = "publicAccessBlock";
pub const FIELDS: [&str; 4] = [
    "BlockPublicAcls",
    "IgnorePublicAcls",
    "BlockPublicPolicy",
    "RestrictPublicBuckets",
];

pub fn permission(method: &str) -> &'static str {
    if method == "GET" {
        "s3:GetBucketPublicAccessBlock"
    } else {
        "s3:PutBucketPublicAccessBlock"
    }
}

pub enum Operation {
    Get,
    Put,
    Delete,
}

pub fn operation(
    name: &str,
    method: &str,
    params: &[(String, String)],
) -> Result<Operation, Failure> {
    if !valid_name(name) {
        return Err(Failure::new(
            "InvalidBucketName",
            "Use a DNS-compatible bucket name of 3–63 characters.",
        ));
    }
    if params.iter().any(|(k, _)| k == "delete") {
        return Err(Failure::new(
            "InvalidArgument",
            "Use POST with an empty delete query and no other selector.",
        ));
    }
    for (key, _) in params {
        if key != SELECTOR && key != "x-id" {
            return Err(Failure::new(
                "InvalidArgument",
                format!("Incompatible bucket query: {key}"),
            ));
        }
    }
    if !params.iter().any(|(k, v)| k == SELECTOR && v.is_empty()) {
        return Err(Failure::new(
            "InvalidArgument",
            "Bucket subresource must not have a value.",
        ));
    }
    match method {
        "GET" => Ok(Operation::Get),
        "PUT" => Ok(Operation::Put),
        "DELETE" => Ok(Operation::Delete),
        _ => Err(Failure::new(
            "MethodNotAllowed",
            "Unsupported bucket configuration method.",
        )),
    }
}

pub fn malformed() -> Failure {
    Failure::new(
        "MalformedXML",
        "Expected a supported PublicAccessBlockConfiguration.",
    )
}

pub fn settings(fields: [Option<String>; 4]) -> Result<[bool; 4], Failure> {
    let mut result = [false; 4];
    for (entry, value) in result.iter_mut().zip(fields) {
        *entry = match value.as_deref() {
            None | Some("false") => false,
            Some("true") => true,
            _ => {
                return Err(Failure::new(
                    "MalformedXML",
                    "Public access block values must be true or false.",
                ));
            }
        };
    }
    Ok(result)
}

pub fn audit_action(
    name: &str,
    method: &str,
    params: &[(String, String)],
    bucket_path: bool,
) -> Option<&'static str> {
    if !bucket_path || !valid_name(name) || !params.iter().any(|(k, _)| k == SELECTOR) {
        return None;
    }
    match method {
        "PUT" => Some("PutBucketPublicAccessBlock"),
        "DELETE" => Some("DeleteBucketPublicAccessBlock"),
        _ => None,
    }
}

/// Only completed operations and client errors enter the event history.
pub fn record(error: Option<&Failure>) -> bool {
    !error.is_some_and(|e| {
        matches!(
            e.code,
            "InternalError" | "NotImplemented" | "ServiceUnavailable"
        )
    })
}

pub fn region<'a>(header: &'a str, credential_scope: Option<&'a str>) -> &'a str {
    let requested = credential_scope
        .and_then(|value| {
            let mut parts = value.split('/');
            let region = parts.nth(2)?;
            parts.next().map(|_| region)
        })
        .unwrap_or(header);
    if crate::aws::REGIONS.contains(&requested) {
        requested
    } else {
        "us-east-1"
    }
}
