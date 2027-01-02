use super::*;

#[test]
fn exact_before_fragment_and_specific_before_generic() {
    let select =
        |errors: &[&str], kind: &str| family::select(errors, kind).map(|(name, _)| name.to_owned());
    assert_eq!(
        select(&["ObjectNotFoundException", "NotFound"], "notfound").as_deref(),
        Some("NotFound")
    );
    assert_eq!(
        select(&["ConflictException", "KeyAlreadyExistsFault"], "conflict").as_deref(),
        Some("KeyAlreadyExistsFault")
    );
    assert_eq!(
        family::select(&["InvalidRequestException"], "limit"),
        Some(("InvalidRequestException", "validation"))
    );
    assert_eq!(
        select(
            &[
                "KMSNotFoundException",
                "EncryptionKeyNotFound",
                "TagNotFound",
                "RequestNotFound",
                "QuotaThrottlingNotFound"
            ],
            "notfound"
        ),
        None
    );
    assert_eq!(
        select(
            &["RoleAccessDeniedException", "ForbiddenException"],
            "denied"
        ),
        None
    );
    assert_eq!(
        select(
            &["InvalidParameterCombinationException", "ClientException"],
            "unsupported"
        )
        .as_deref(),
        Some("ClientException")
    );
}

#[test]
fn selected_service_models_determine_status_and_code() {
    for (model, operation, kind, preferred, code, status) in [
        (
            "rds",
            "DescribeDBInstances",
            "notfound",
            "",
            "DBInstanceNotFoundFault",
            404,
        ),
        (
            "rds",
            "CreateDBInstance",
            "notfound",
            "DBSubnetGroupNotFoundFault",
            "DBSubnetGroupNotFoundFault",
            404,
        ),
        (
            "rds",
            "CreateDBInstance",
            "limit",
            "NotModeled",
            "InstanceQuotaExceededFault",
            400,
        ),
        ("rds", "", "serialization", "", "MalformedQueryString", 400),
        ("rds", "", "denied", "", "AccessDenied", 403),
        (
            "rds",
            "DeleteDBInstance",
            "missing",
            "InvalidParameterCombination",
            "InvalidParameterCombination",
            400,
        ),
        (
            "rds",
            "CreateDBInstance",
            "unimplemented",
            "InvalidSubnet",
            "UnknownOperationException",
            501,
        ),
        (
            "ec2",
            "AllocateAddress",
            "unsupported",
            "",
            "UnsupportedOperation",
            400,
        ),
        (
            "ec2",
            "AllocateAddress",
            "denied",
            "",
            "UnauthorizedOperation",
            403,
        ),
        (
            "ec2",
            "AllocateAddress",
            "validation",
            "DryRunOperation",
            "DryRunOperation",
            412,
        ),
        (
            "ec2",
            "AllocateAddress",
            "internal",
            "",
            "InternalError",
            500,
        ),
        (
            "workspaces-instances",
            "CreateVolume",
            "limit",
            "",
            "ServiceQuotaExceededException",
            402,
        ),
        (
            "kinesis",
            "ListStreams",
            "denied",
            "",
            "AccessDeniedException",
            403,
        ),
        (
            "kinesis",
            "GetRecords",
            "denied",
            "",
            "AccessDeniedException",
            400,
        ),
        (
            "mediapackage",
            "CreateChannel",
            "limit",
            "",
            "TooManyRequestsException",
            429,
        ),
        (
            "kafka",
            "CreateCluster",
            "denied",
            "",
            "ForbiddenException",
            403,
        ),
        (
            "swf",
            "CountClosedWorkflowExecutions",
            "denied",
            "",
            "OperationNotPermittedFault",
            400,
        ),
        (
            "timestream-query",
            "Query",
            "internal",
            "",
            "InternalServerException",
            400,
        ),
        (
            "timestream-query",
            "DescribeEndpoints",
            "internal",
            "",
            "InternalServerException",
            500,
        ),
        (
            "cloudcontrol",
            "CancelResourceRequest",
            "stale",
            "",
            "ConcurrentModificationException",
            500,
        ),
        (
            "connecthealth",
            "ActivateSubscription",
            "denied",
            "",
            "AccessDeniedException",
            401,
        ),
    ] {
        if !cfg!(feature = "all-services") && !crate::names().any(|n| n == model) {
            continue;
        }
        let service = crate::load(model).unwrap();
        assert!(operation.is_empty() || service.model().operations.contains_key(operation));
        let f = Fault {
            kind: kind.into(),
            message: "original message".into(),
        };
        assert_eq!(
            mapped(&service, operation, &f, Some(preferred)),
            (code.to_owned(), status, f.message),
            "{model} {operation} {kind}"
        );
    }
}
