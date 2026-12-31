use super::*;

fn request(region: &str) -> Request<Vec<u8>> {
    Request::post("/")
        .header("x-simulator-region", region)
        .body(Vec::new())
        .unwrap()
}
#[test]
fn caller_region_is_not_the_global_resource_scope() {
    let mut r = request("");
    assert_eq!(caller(&r), "us-east-1");
    r.headers_mut()
        .insert("x-simulator-region", "eu-west-1".parse().unwrap());
    assert_eq!(caller(&r), "eu-west-1");
    r.headers_mut().insert(
        "authorization",
        "Credential=TCSIM/date/us-east-2/rds/aws4_request, SignedHeaders=host"
            .parse()
            .unwrap(),
    );
    assert_eq!(caller(&r), "us-east-2");
    r.headers_mut()
        .insert("authorization", "Credential=TCSIM/bad".parse().unwrap());
    assert_eq!(caller(&r), "eu-west-1");
}

#[cfg(any(feature = "service-rds", feature = "all-services"))]
#[test]
fn selector_error_order_and_region_allowlist() {
    let s = crate::load("rds").unwrap();
    let allowed = ["us-east-1".into(), "eu-west-1".into()];
    let mut r = request("eu-west-1");
    let headers = r.headers_mut();
    headers.insert("authorization", "unrecognized".parse().unwrap());
    headers.insert("x-amz-security-token", "dummy".parse().unwrap());
    assert_eq!(region(&s, &r, &allowed).unwrap_err().kind, "denied");
    r.headers_mut().insert(
        "authorization",
        "Credential=TCSIM/date/ap-east-1/rds/aws4_request"
            .parse()
            .unwrap(),
    );
    assert_eq!(
        region(&s, &r, &allowed).unwrap_err().message,
        "Session tokens are not supported."
    );
    r.headers_mut().remove("x-amz-security-token");
    assert_eq!(
        region(&s, &r, &allowed).unwrap_err().message,
        "Region header and credential scope disagree."
    );
    r.headers_mut().remove("x-simulator-region");
    assert_eq!(
        region(&s, &r, &allowed).unwrap_err().message,
        "Unsupported simulator region."
    );
    r.headers_mut().remove("authorization");
    assert_eq!(region(&s, &r, &allowed).unwrap(), "us-east-1");
    assert!(region(&s, &r, &[]).is_err());
}

#[cfg(feature = "all-services")]
#[test]
fn service_endpoints_do_not_change_caller_region() {
    for (name, ok, bad, global) in [
        ("savingsplans", "us-east-1", "us-east-2", true),
        ("globalaccelerator", "us-west-2", "us-east-1", true),
        ("health", "us-east-2", "us-west-2", true),
        ("trustedadvisor", "ap-northeast-2", "ap-northeast-1", true),
        ("marketplace-catalog", "us-east-1", "us-west-2", false),
        ("devicefarm", "us-west-2", "us-east-1", false),
        ("chime-sdk-meetings", "il-central-1", "eu-west-1", false),
        ("chime-sdk-messaging", "eu-central-1", "eu-west-1", false),
        ("continuum", "us-west-2", "eu-west-2", false),
        ("wickr", "eu-central-2", "us-west-2", false),
        ("comprehendmedical", "eu-west-2", "eu-central-1", false),
        ("nova-act", "us-east-1", "us-west-2", false),
        ("connecthealth", "eu-west-2", "eu-west-1", false),
        ("elementalinference", "ap-south-1", "us-east-2", false),
        ("medical-imaging", "eu-west-1", "us-east-2", false),
        ("devops-agent", "us-gov-west-1", "ap-northeast-3", false),
        ("workspaces-thin-client", "ca-central-1", "us-east-2", false),
    ] {
        let service = crate::load(name).unwrap();
        let supported = [ok.into(), bad.into()];
        let r = request(ok);
        assert_eq!(
            region(&service, &r, &supported).unwrap(),
            if global { "aws-global" } else { ok },
            "{name}"
        );
        assert_eq!(caller(&r), ok);
        assert_eq!(
            region(&service, &request(bad), &supported)
                .unwrap_err()
                .kind,
            "validation",
            "{name}"
        );
        assert_eq!(
            region(&service, &request(bad), &[]).unwrap_err().message,
            "Unsupported simulator region."
        );
    }
}

#[cfg(feature = "all-services")]
#[test]
fn global_scope_can_depend_on_operation_or_resource() {
    let ce = crate::load("ce").unwrap();
    let mut r = request("us-west-2");
    let supported = ["us-west-2".into()];
    r.headers_mut().insert(
        "x-amz-target",
        "AWSInsightsIndexService.GetCostAndUsage".parse().unwrap(),
    );
    assert_eq!(
        region(&ce, &r, &supported).unwrap_err().message,
        "The Cost Explorer query endpoint is in us-east-1."
    );
    r.headers_mut().insert(
        "x-amz-target",
        "AWSInsightsIndexService.DescribeCostCategoryDefinition"
            .parse()
            .unwrap(),
    );
    assert_eq!(region(&ce, &r, &supported).unwrap(), "aws-global");
    let dx = crate::load("directconnect").unwrap();
    for resource in ["gateway", "association", "proposal"] {
        assert_eq!(scope(&dx, resource, "us-west-2"), "aws-global");
    }
    for resource in ["connection", "virtualInterface", "unknown"] {
        assert_eq!(scope(&dx, resource, "us-west-2"), "us-west-2");
    }
}

#[cfg(feature = "all-services")]
#[test]
fn legacy_environment_cleanup_requires_empty_read_or_delete() {
    let s = crate::load("workspaces-thin-client").unwrap();
    let supported = ["us-east-2".into()];
    for (method, path, body, ok) in [
        ("GET", "/environments", "", true),
        ("DELETE", "/%65nvironments/abc", "", true),
        ("POST", "/environments", "", false),
        ("DELETE", "/devices/abc", "", false),
        ("GET", "/environments", "{}", false),
    ] {
        let r = Request::builder()
            .method(method)
            .uri(path)
            .header("x-simulator-region", "us-east-2")
            .body(body.as_bytes().to_vec())
            .unwrap();
        assert_eq!(region(&s, &r, &supported).is_ok(), ok);
    }
}
