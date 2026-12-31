use super::*;

fn request(method: &str, uri: &str, service: &str, target: &str) -> Request<Vec<u8>> {
    Request::builder()
        .method(method)
        .uri(uri)
        .header("x-simulator-service", service)
        .header("x-amz-target", target)
        .body(Vec::new())
        .unwrap()
}

fn selected() -> Index {
    let services = crate::names()
        .map(|name| crate::load(name).unwrap())
        .collect();
    Index::new(services).unwrap()
}

#[test]
fn selected_models_bind_without_claiming_native_query_services() {
    let index = selected();
    assert!(
        index
            .services()
            .iter()
            .map(|s| s.definition().model.as_str())
            .eq(crate::names())
    );
    for name in [
        "iam",
        "sts",
        "sns",
        "elasticloadbalancing",
        "cloudformation",
        "ec2",
        "sqs",
        "monitoring",
        "autoscaling-plans",
        "s3",
    ] {
        assert!(!index.owns(&request("POST", "/", name, "")), "{name}");
    }
    for target in ["Unknown", ".Unknown", "OtherService.Call"] {
        let r = request("POST", "/", "rds", target);
        assert!(!index.owns(&r));
        assert!(index.query(&r).is_none());
    }
    for s in index.services() {
        let m = s.model();
        let signing = m.signing_name();
        match m.metadata.protocol.as_str() {
            "query" | "ec2" => {
                let r = request("GET", "/invalid", signing, "");
                assert_eq!(index.owns(&r), m.metadata.protocol != "ec2");
                assert_eq!(
                    index.query(&r).unwrap().definition().model,
                    s.definition().model
                );
            }
            "rest-json" => assert!(index.owns(&request("GET", "/", signing, ""))),
            "json" => {
                let prefix = m.metadata.target_prefix.as_deref().unwrap();
                for target in [prefix, prefix.rsplit('.').next().unwrap()] {
                    assert!(index.owns(&request("POST", "/", "", &format!("{target}.Unknown"))));
                }
            }
            other => panic!("unexpected protocol {other}"),
        }
    }
}

#[cfg(any(feature = "all-services", feature = "service-rds"))]
#[test]
fn signing_scope_takes_priority_but_target_selects_json() {
    let index = Index::new(vec![crate::load("rds").unwrap()]).unwrap();
    for (service, scope, claimed) in [
        ("rds", "", true),
        ("iam", "TCSIM/date/region/rds/aws4_request", true),
        ("rds", "TCSIM/date/region/iam/aws4_request", false),
        ("rds", "malformed", false),
    ] {
        let mut r = request("POST", "/", service, "");
        if !scope.is_empty() {
            r.headers_mut().insert(
                "authorization",
                format!("AWS4-HMAC-SHA256 Credential={scope}, SignedHeaders=host")
                    .parse()
                    .unwrap(),
            );
        }
        assert_eq!(index.owns(&r), claimed);
        assert_eq!(index.query(&r).is_some(), claimed);
        r.headers_mut().insert(
            "x-amz-target",
            "AmazonRDS.DescribeDBSubnetGroups".parse().unwrap(),
        );
        assert!(!index.owns(&r));
        assert!(index.query(&r).is_none());
    }
    let result = Index::new(vec![
        crate::load("rds").unwrap(),
        crate::load("rds").unwrap(),
    ]);
    assert_eq!(
        result.err().unwrap().to_string(),
        "catalog service rds is registered twice"
    );
}

#[cfg(feature = "all-services")]
#[test]
fn shared_json_prefix_aliases_and_refusals() {
    let index = selected();
    for (target, model, iam) in [
        (
            "Timestream_20181101.DescribeEndpoints",
            "timestream-write",
            "timestream",
        ),
        (
            "Timestream_20181101.Query",
            "timestream-query",
            "timestream",
        ),
        (
            "Timestream_20181101.CreateDatabase",
            "timestream-write",
            "timestream",
        ),
        (
            "com.amazonaws.codeconnections.CodeConnections_20231201.CreateConnection",
            "codeconnections",
            "codeconnections",
        ),
        (
            "CodeConnections_20231201.CreateConnection",
            "codeconnections",
            "codeconnections",
        ),
        (
            "com.amazonaws.codestar.connections.CodeStar_connections_20191201.CreateConnection",
            "codeconnections",
            "codestar-connections",
        ),
        (
            "CodeStar_connections_20191201.CreateConnection",
            "codeconnections",
            "codestar-connections",
        ),
    ] {
        let r = request("POST", "/", "rds", target);
        let found = index.resolve(&r).ok().unwrap();
        assert_eq!(found.service.definition().model, model);
        assert_eq!(found.service.definition().iam_prefix, iam);
        assert_eq!(found.name, target.rsplit('.').next().unwrap());
        assert!(found.labels.is_empty());
    }
    for (method, path, op, code, status) in [
        (
            "POST",
            "/",
            "CreateBatchLoadTask",
            "UnknownOperationException",
            501,
        ),
        ("POST", "/", "Missing", "UnknownOperationException", 400),
        ("GET", "/", "Query", "SerializationException", 400),
        ("POST", "/x", "Query", "SerializationException", 400),
    ] {
        let r = request(method, path, "", &format!("Timestream_20181101.{op}"));
        let fault = index.resolve(&r).err().unwrap();
        assert_eq!((fault.code, fault.status), (code, status));
    }
}

#[cfg(feature = "all-services")]
#[test]
fn shared_rest_names_route_by_path_and_ivs_resource_type() {
    let index = selected();
    for (kind, model) in [
        ("stage", "ivs-realtime"),
        ("channel", "ivs"),
        ("other", "ivs"),
    ] {
        let path = format!("/tags/arn:aws:ivs:us-east-1:000000000000:{kind}%2Fexample");
        let r = request("GET", &path, "ivs", "");
        let found = index.resolve(&r).ok().unwrap();
        assert_eq!(found.service.definition().model, model);
        assert_eq!(found.name, "ListTagsForResource");
        assert!(found.labels["resourceArn"].ends_with("/example"));
    }
    let r = request("POST", "/endpoints/a%20b/invocations", "sagemaker", "");
    let found = index.resolve(&r).ok().unwrap();
    assert_eq!(found.name, "InvokeEndpoint");
    assert_eq!(found.labels["EndpointName"], "a b");
    let r = request("GET", "/missing", "chime", "");
    let fault = index.resolve(&r).err().unwrap();
    assert_eq!(fault.status, 404);
    assert_eq!(fault.service.unwrap().definition().model, "chime-sdk-voice");
    let r = request("GET", "/missing", "other", "");
    assert!(index.resolve(&r).err().unwrap().service.is_none());
}

#[cfg(feature = "all-services")]
#[test]
fn cbor_uses_sorted_bindings_after_json_registration() {
    let index = Index::new(vec![
        crate::load("timestream-write").unwrap(),
        crate::load("timestream-query").unwrap(),
    ])
    .unwrap();
    let mut r = request("POST", "/", "timestream", "");
    r.headers_mut()
        .insert("smithy-protocol", "rpc-v2-cbor".parse().unwrap());
    assert!(index.owns(&r));
    assert_eq!(
        index.cbor(&r).unwrap().definition().model,
        "timestream-query"
    );
}
