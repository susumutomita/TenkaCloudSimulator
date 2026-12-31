use super::*;
#[test]
fn exact_body_bound_and_distinct_diagnostic() {
    let mut data = vec![0; MAX_REQUEST_BYTES];
    assert_eq!(read(&data, 0).unwrap().len(), MAX_REQUEST_BYTES);
    data.push(0);
    assert_eq!(
        read(&data, 0).unwrap_err(),
        Fault::invalid("Catalog requests are limited to 256 KiB.")
    );
    assert_eq!(
        read(&data, MAX_REQUEST_BYTES).unwrap_err(),
        Fault::invalid(
            "This operation accepts a request body of at most 262144 bytes in the simulator."
        )
    );
}

#[test]
fn strict_decoding_preserves_order_and_bytes() {
    let f = fields(b"&A=x+y&%41=a%2Bb&%ff=%3b=%ff&empty&").unwrap();
    assert_eq!(f[b"A".as_slice()], [b"x y".to_vec(), b"a+b".to_vec()]);
    assert_eq!(f[b"\xff".as_slice()], [b";=\xff".to_vec()]);
    assert_eq!(f[b"empty".as_slice()], [Vec::<u8>::new()]);
    assert!(fields(&vec![b'&'; 9999]).is_some());
    assert!(fields(&vec![b'&'; 10000]).is_none());
    for s in [";", "k=1;2", "k=%", "%xy=v", "k=a%A", "a=1&b=%az"] {
        assert!(fields(s.as_bytes()).is_none());
    }
}

#[test]
fn media_parameter_errors_follow_parse_media_type() {
    let check = |params: &str| {
        media::matches(format!("APPLICATION/X-WWW-FORM-URLENCODED ; {params}").as_bytes())
    };
    assert!(check("malformed"));
    assert!(check("param=ok; PARAM=\"ok\""));
    assert!(check(r#"p="a\;b";p="a;b""#));
    assert!(!check("charset=utf-8; Charset=UTF-8"));
    assert!(!check("p=one ; p=two"));
    assert!(!media::matches(b"application/json"));
}

#[cfg(any(feature = "all-services", feature = "service-rds"))]
#[test]
fn action_precedes_version_and_utf8_waits_for_query_input() {
    let service = crate::load("rds").unwrap();
    let request = |uri: &str, body: &str| {
        Request::post(uri)
            .header(
                "content-type",
                "application/x-www-form-urlencoded; charset=utf-8",
            )
            .body(body.as_bytes().to_vec())
            .unwrap()
    };
    for (body, kind) in [
        ("Action=unknown&k=%", "MalformedQueryString"),
        ("Action=&Action=unknown", "MissingAction"),
        ("Action=unknown&Action=", "MalformedQueryString"),
        ("Action=unknown", "InvalidAction"),
        ("Action=AddRoleToDBCluster", "UnknownOperationException"),
        ("Action=AddTagsToResource", "MissingParameter"),
        (
            "Action=AddTagsToResource&Version=2014-10-31&Version=2014-10-31",
            "InvalidParameterValue",
        ),
        (
            "Action=AddTagsToResource&Version=wrong&k=%ff",
            "InvalidParameterValue",
        ),
    ] {
        let err = parse(&service, &request("/", body)).unwrap_err();
        assert_eq!(err.kind, kind, "{body}");
    }
    let body = "Action=AddTagsToResource&Version=2014-10-31";
    let mut get = request("/", body);
    *get.method_mut() = Method::GET;
    assert_eq!(
        parse(&service, &get).unwrap_err().kind,
        "MalformedQueryString"
    );
    for path in ["/other", "/?x"] {
        assert_eq!(
            parse(&service, &request(path, body)).unwrap_err().kind,
            "MalformedQueryString"
        );
    }
    for (suffix, message) in [
        (
            "ResourceName=%ff",
            "Parameter ResourceName contains characters XML 1.0 cannot carry.",
        ),
        (
            "A%ff%feB=v",
            "Parameter A?B contains characters XML 1.0 cannot carry.",
        ),
        ("k=%ff&k=ok", "Parameter k must appear once."),
    ] {
        let (name, form) = parse(&service, &request("/?", &format!("{body}&{suffix}"))).unwrap();
        assert_eq!(name, "AddTagsToResource");
        assert_eq!(form.len(), 1);
        let model = service.model();
        assert_eq!(
            crate::query::input_bytes(model, &model.operations[&name], &form)
                .unwrap_err()
                .message,
            message
        );
    }
}
