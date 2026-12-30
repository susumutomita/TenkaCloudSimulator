use super::{path::*, *};
use alloc::{collections::BTreeMap, format};

#[test]
fn outer_slashes_and_raw_path_data() {
    for (template, request, name, value, count) in [
        ("/files/{id}", "/files/42/", "id", "42", 1),
        ("/{proxy+}", "/feed/", "proxy", "feed/", 0),
        (
            "/files/{id}/{rest+}",
            "/files/42/a//b///",
            "rest",
            "a//b///",
            1,
        ),
        (
            "///literal/{key}//{rest+}///",
            "/literal/%2F//./../tail",
            "key",
            "%2F",
            2,
        ),
        ("/{same}/{same}", "/first/last", "same", "last", 0),
        ("/{proxy+}", "/a/../b", "proxy", "a/../b", 0),
        ("/{x}/b", "/a/b", "x", "a", 1),
    ] {
        let (captures, literals) = RequestPath::parse(request).match_path(template).unwrap();
        assert_eq!(captures[name], value);
        assert_eq!(literals, count);
    }
    assert_eq!(split_path("/a//b/"), ["a", "", "b"]);
    assert!(split_path("/").is_empty());
    for (template, request) in [
        ("/{rest+}", "/"),
        ("/a/{rest+}", "/a///"),
        ("/{p+}/b", "/a/b"),
        ("/{+}", "/a"),
        ("/{}", "/a"),
        ("/a", "/a/z"),
        ("/b", "/a"),
        ("/b/c", "/b"),
    ] {
        assert!(RequestPath::parse(request).match_path(template).is_none());
    }
}

#[test]
fn resource_priority_precedes_method_fallback() {
    let resources = [
        ("/{proxy+}", 0),
        ("/{a}/b/c", 1),
        ("/a/{proxy+}", 2),
        ("/a/{id}/{tail+}", 3),
        ("/a/{x}/{rest+}", 4),
    ];
    let (selected, params) = select("/a/b/c", resources).unwrap();
    assert_eq!(selected, 3);
    assert_eq!(params["id"], "b");
    let methods = BTreeMap::from([("ANY".into(), true), ("GET".into(), false)]);
    assert!(method(&methods, "GET", |ok| *ok).is_err());
    assert!(method(&methods, "PUT", |ok| *ok).is_ok());
    assert!(select("/", [("/", 0)]).is_ok());
    assert!(select("/a?", resources).is_err());
    assert!(select(&format!("/{}", "x".repeat(1024)), resources).is_err());
}

#[test]
fn dispatch_scope_precedence_and_limits() {
    assert!(!matches("s3", "/_execute-api/", ""));
    // Exercise service selection on a synthetic, unsigned local scope.
    for (service, expected) in [("apigateway", true), ("execute-api", true), ("s3", false)] {
        for &region in crate::aws::REGIONS {
            let components = ["TCSIM", "20260101", region, service, "aws4_request"];
            let header = format!("Credential={}", components.join("/"));
            assert_eq!(matches("", "/", &header), expected);
            let scope = Scope {
                authorization: &header,
                ..Default::default()
            };
            if expected {
                assert_eq!(scope.region(service, "").unwrap(), region);
            }
            assert!(scope.region("other", region).is_err());
        }
    }
    let scope = Scope {
        authorization: "Bearer app",
        ..Default::default()
    };
    assert!(scope.region("apigateway", "").is_err());
    let url = "us-east-1/abcde01234/live/a//b/";
    assert_eq!(
        invocation(&scope, url, "GET", EVENT_LIMIT).unwrap().suffix,
        "a//b/"
    );
    assert!(invocation(&scope, url, "GET", EVENT_LIMIT + 1).is_err());
    assert!(invocation(&scope, url, "ANY", 0).is_err());
    assert!(invocation(&scope, "us-east-1/abcde01234/!", "GET", 0).is_err());
    assert!(path_part("{proxy+}"));
    assert!(!path_part("{a-b}"));
    let mismatch = Scope {
        region: "us-west-2",
        presigned: true,
        ..Default::default()
    };
    assert_eq!(
        mismatch.region("execute-api", "us-east-1").unwrap_err(),
        bad("Region header and endpoint disagree.")
    );
}
