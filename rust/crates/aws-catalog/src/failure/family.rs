//! Ordered name candidates from catalog.errorFamilies. Model error order
//! breaks ties within a fragment, never across different candidates.
fn candidates(kind: &str) -> &'static [&'static str] {
    match kind {
        "validation" | "unsupported" => &[
            "ValidationException",
            "InvalidParameterException",
            "InvalidParameterValueException",
            "InvalidParametersException",
            "InvalidInputException",
            "InvalidRequestException",
            "BadRequestException",
            "InvalidArgumentException",
            "InvalidParameterCombinationException",
            "ClientException",
            "BadRequest",
            "InvalidInput",
            "ArgumentException",
            "InvalidGatewayRequestException",
            "InvalidParameterValues",
            "ValidationError",
        ],
        "notfound" => &[
            "ResourceNotFoundException",
            "NotFoundException",
            "NotFound",
            "NoSuch",
            "DoesNotExist",
            "UnknownResource",
        ],
        "conflict" => &[
            "ResourceAlreadyExistsException",
            "AlreadyExistsException",
            "AlreadyExists",
            "NameExists",
            "Duplicate",
            "NameInUse",
            "ResourceInUseException",
        ],
        "dependents" => &[
            "NotEmpty",
            "ResourceInUseException",
            "InUse",
            "DependencyViolation",
        ],
        "limit" => &[
            "ServiceQuotaExceededException",
            "LimitExceededException",
            "QuotaExceeded",
            "LimitExceeded",
        ],
        "tags" => &[
            "TooManyTagsException",
            "TagsLimitExceededException",
            "TagLimitExceededException",
            "TooManyTags",
            "TagLimit",
            "TagsLimit",
            "LimitExceededException",
        ],
        "mismatch" => &[
            "IdempotentParameterMismatchException",
            "IdempotentParameterMismatch",
            "IncompatibleParameterError",
            "Idempotency",
        ],
        "stale" => &[
            "InvalidTokenException",
            "VersionMismatchException",
            "ConcurrentModificationException",
            "InvalidRevisionException",
            "PreconditionFailed",
            "VersionConflict",
        ],
        "denied" => &["AccessDeniedException", "ForbiddenError"],
        "internal" => &[
            "InternalServerException",
            "InternalFailure",
            "InternalServiceError",
            "InternalServerError",
            "ServiceException",
            "ServerException",
        ],
        "serialization" => &["SerializationException"],
        "token" => &[
            "InvalidNextTokenException",
            "InvalidNextToken",
            "InvalidToken",
            "InvalidPaginationToken",
            "InvalidPaginationTokenException",
            "ValidationException",
            "InvalidParameterException",
            "InvalidParameterValueException",
            "InvalidInputException",
            "InvalidRequestException",
            "BadRequestException",
        ],
        _ => &[],
    }
}

fn unrelated(name: &str, kind: &str) -> bool {
    let lower = name.to_ascii_lowercase();
    kind == "denied"
        || lower.starts_with("kms")
        || lower.starts_with("encryptionkey")
        || (kind != "tags" && lower.contains("tag"))
        || (lower.contains("request") && !matches!(kind, "validation" | "unsupported" | "token"))
        || lower.contains("throttl")
}

fn pick<'a>(errors: &[&'a str], kind: &str, choices: &[&str]) -> Option<&'a str> {
    for exact in [true, false] {
        for &choice in choices {
            if kind == "unsupported" && choice == "InvalidParameterCombinationException" {
                continue;
            }
            for &name in errors {
                let matches = if exact {
                    name == choice
                } else {
                    name.contains(choice) && !unrelated(name, kind)
                };
                if matches {
                    return Some(name);
                }
            }
        }
    }
    None
}

pub(super) fn select<'a, 'k>(errors: &[&'a str], kind: &'k str) -> Option<(&'a str, &'k str)> {
    let generic: &[&str] = match kind {
        "conflict" | "dependents" | "stale" => &["ConflictException", "Conflict"],
        "mismatch" => &["ConflictException"],
        _ => &[],
    };
    for options in [candidates(kind), generic] {
        if let Some(code) = pick(errors, kind, options) {
            return Some((code, kind));
        }
    }
    if matches!(
        kind,
        "stale" | "conflict" | "dependents" | "mismatch" | "token" | "notfound" | "limit" | "tags"
    ) {
        return pick(errors, "validation", candidates("validation"))
            .map(|name| (name, "validation"));
    }
    None
}

pub(super) fn default(kind: &str) -> (&'static str, u16) {
    match kind {
        "validation" | "unsupported" | "token" => ("ValidationException", 400),
        "notfound" => ("ResourceNotFoundException", 404),
        "conflict" | "dependents" | "stale" => ("ConflictException", 409),
        "limit" | "tags" => ("LimitExceededException", 400),
        "mismatch" => ("IdempotentParameterMismatchException", 400),
        "denied" => ("AccessDeniedException", 403),
        "serialization" => ("SerializationException", 400),
        _ => ("InternalFailure", 500),
    }
}

pub(super) fn query(kind: &str) -> (&'static str, u16) {
    match kind {
        "denied" => ("AccessDenied", 403),
        "internal" => ("InternalFailure", 500),
        "serialization" => ("MalformedQueryString", 400),
        _ => ("InvalidParameterValue", 400),
    }
}

pub(super) fn ec2<'a>(kind: &str, preferred: Option<&'a str>) -> (&'a str, u16) {
    let code = preferred.unwrap_or(match kind {
        "validation" | "notfound" | "missing" => "InvalidParameterValue",
        "unsupported" => "UnsupportedOperation",
        "serialization" => "InvalidRequest",
        "conflict" | "stale" => "IncorrectState",
        "dependents" => "DependencyViolation",
        "limit" => "ResourceLimitExceeded",
        "tags" => "TagLimitExceeded",
        "mismatch" => "IdempotentParameterMismatch",
        "token" => "InvalidNextToken",
        "denied" => "UnauthorizedOperation",
        "internal" => "InternalError",
        _ => "",
    });
    let status = match code {
        "UnauthorizedOperation" => 403,
        "DryRunOperation" => 412,
        "InternalError" => 500,
        _ => 400,
    };
    (code, status)
}
