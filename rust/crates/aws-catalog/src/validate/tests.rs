use super::*;

fn object(body: &str) -> Raw {
    Raw::Object(crate::raw::json_object(body.as_bytes()).unwrap())
}

#[test]
fn selected_operations_validate_before_dispatch() {
    let cases = [
        (
            "service-quotas",
            "ListServices",
            r#"{"DesiredValue":"1","MaxResults":"12"}"#,
            "MaxResults must be a JSON number.",
            None,
        ),
        (
            "service-quotas",
            "ListServices",
            r#"{"DesiredValue":null}"#,
            "DesiredValue must be a JSON number.",
            None,
        ),
        (
            "codecommit",
            "GetRepository",
            "{}",
            "Missing required member GetRepositoryInput.repositoryName.",
            None,
        ),
        (
            "codecommit",
            "GetFile",
            r#"{"repositoryName":"a"}"#,
            "Missing required member GetFileInput.filePath.",
            Some("PathRequiredException"),
        ),
        (
            "codecommit",
            "PutFile",
            "{}",
            "Missing required member PutFileInput.repositoryName.",
            Some("RepositoryNameRequiredException"),
        ),
        (
            "ec2",
            "CreateVpcEndpoint",
            "{}",
            "Missing required member CreateVpcEndpointRequest.VpcId.",
            Some("MissingParameter"),
        ),
        (
            "cloudtrail",
            "LookupEvents",
            r#"{"MaxResults":51}"#,
            "LookupEventsRequest.MaxResults must be at most 50.",
            Some("InvalidMaxResultsException"),
        ),
        (
            "cloudtrail",
            "LookupEvents",
            r#"{"EventCategory":"other"}"#,
            "LookupEventsRequest.EventCategory must be one of insight.",
            Some("InvalidEventCategoryException"),
        ),
        (
            "cloudtrail",
            "LookupEvents",
            r#"{"LookupAttributes":[{"AttributeKey":"Username"}]}"#,
            "Missing required member LookupEventsRequest.LookupAttributes[0].AttributeValue.",
            Some("InvalidLookupAttributesException"),
        ),
        (
            "cloudtrail",
            "LookupEvents",
            r#"{"Unknown":true}"#,
            "Unknown member LookupEventsRequest.Unknown is not part of the official input shape.",
            None,
        ),
        (
            "acm",
            "GetAccountConfiguration",
            r#"{"field":true}"#,
            "This operation accepts no input members.",
            None,
        ),
    ];
    for (model, op, body, message, code) in cases {
        if !cfg!(feature = "all-services") && !crate::names().any(|n| n == model) {
            continue;
        }
        let service = crate::load(model).unwrap();
        let failure = input(&service, op, &object(body)).unwrap_err();
        assert_eq!(failure.fault.kind, "validation", "{model}.{op}");
        assert_eq!(failure.fault.message, message, "{model}.{op}");
        assert_eq!(failure.code.as_deref(), code, "{model}.{op}");
    }
}

#[cfg(any(feature = "all-services", feature = "service-cloudtrail"))]
#[test]
fn cloudtrail_remaps_only_on_failure_and_keeps_original_message() {
    let service = crate::load("cloudtrail").unwrap();
    let call = |s: &str| input(&service, "LookupEvents", &object(s));
    assert_eq!(
        call(r#"{"MaxResults":"50"}"#).unwrap()["MaxResults"],
        Canonical::Integer(50)
    );
    let f = call(r#"{"EventCategory":"other","MaxResults":"50"}"#).unwrap_err();
    assert_eq!(f.code.as_deref(), Some("InvalidMaxResultsException"));
    assert_eq!(
        f.fault.message,
        "LookupEventsRequest.EventCategory must be one of insight."
    );
    let f =
        call(r#"{"EventCategory":"other","MaxResults":50,"LookupAttributes":[null]}"#).unwrap_err();
    assert_eq!(f.code.as_deref(), Some("InvalidEventCategoryException"));
}

#[cfg(any(feature = "all-services", feature = "service-comprehendmedical"))]
#[test]
fn medical_remap_uses_utf8_bytes_only_on_shape_failure() {
    let service = crate::load("comprehendmedical").unwrap();
    let call = |text: String| {
        input(
            &service,
            "DetectPHI",
            &Raw::Object(BTreeMap::from([("Text".into(), Raw::String(text))])),
        )
    };
    assert_eq!(
        call("x".repeat(20_000)).unwrap()["Text"],
        Canonical::String("x".repeat(20_000))
    );
    // Byte checks on otherwise valid strings belong to the operation hook.
    assert!(call("界".repeat(7000)).is_ok());
    let failure = call("x".repeat(20_001)).unwrap_err();
    assert_eq!(failure.fault.message, "Text holds more than 20000 bytes.");
    assert_eq!(
        failure.code.as_deref(),
        Some("TextSizeLimitExceededException")
    );
}

#[cfg(any(feature = "all-services", feature = "service-acm"))]
#[test]
fn empty_request_without_input_shape() {
    let service = crate::load("acm").unwrap();
    assert!(
        input(&service, "GetAccountConfiguration", &object("{}"))
            .unwrap()
            .is_empty()
    );
}

#[cfg(any(feature = "all-services", feature = "service-rds"))]
#[test]
fn query_selector_reaches_the_modeled_validator() {
    let service = crate::load("rds").unwrap();
    let name = "DescribeDBInstances";
    let args = BTreeMap::from([("MaxRecords".into(), vec!["20".into()])]);
    let m = service.model();
    let raw = crate::query::input(m, &m.operations[name], &args).unwrap();
    assert_eq!(
        input(&service, name, &raw).unwrap()["MaxRecords"],
        Canonical::Integer(20)
    );
}
