use super::*;

#[test]
fn strict_scaling_headers() {
    let request = |uri: &str| {
        Request::post(uri).header("content-type", "Application/X-Amz-Json-1.1; charset=UTF-8")
    };
    assert!(scaling(&request("/").body(vec![]).unwrap()).is_ok());
    let r = request("/?")
        .header("X-Simulator-Service", "other")
        .header("x-simulator-service", "other")
        .body(vec![])
        .unwrap();
    assert_eq!(
        scaling(&r).unwrap_err().message,
        "Ambiguous Application Auto Scaling request header."
    );
    for r in [
        request("/?").body(vec![]).unwrap(),
        request("/")
            .header("content-encoding", "")
            .body(vec![])
            .unwrap(),
    ] {
        assert_eq!(
            scaling(&r).unwrap_err().message,
            "Expected AWS JSON 1.1 on the unqualified regional root."
        );
    }
    let r=request("/").header("authorization","AWS4-HMAC-SHA256 Credential=TCSIM/20260501/us-east-1/application-autoscaling/aws4_request").body(vec![]).unwrap();
    assert!(scaling(&r).is_ok());
    assert!(
        scaling(
            &request("/")
                .header("authorization", "other")
                .body(vec![])
                .unwrap()
        )
        .is_err()
    );
}

#[test]
fn scaling_media_rejects_ambiguous_or_extra_parameters() {
    let check = |s: &str| media::valid(&format!("application/x-amz-json-1.1;{s}"));
    for s in [
        "",
        " charset=\"utf-8\"",
        "charset*0=utf-;charset*1=8",
        "charset=ascii; charset*=UTF-8''utf%2D8",
        "p*1=ignored",
    ] {
        assert!(check(s), "{s}");
    }
    for s in [
        "charset=ascii",
        "extra=true",
        "charset=UTF-8;Charset=utf-8",
        "charset",
        "charset=utf-8;foo=x",
        "charset*0=utf-;charset*2=8",
    ] {
        assert!(!check(s), "{s}");
    }
}

#[test]
fn unique_keys_compare_decoded_json_strings() {
    for s in [
        br#"{"x":[1e999,{"x":null}]}"#.as_slice(),
        b"null",
        br#"{"a":"\ud800"}"#,
    ] {
        assert!(unique_group_json(s));
    }
    for s in [
        r#"{"a":false,"\u0061":true}"#,
        r#"[{"x":1,"x":2}]"#,
        "{}]",
        "{} {}",
        "",
        "[1,]",
        r#"{"x":}"#,
        r#"{"\ud800":1,"\ufffd":2}"#,
    ] {
        assert!(!unique_group_json(s.as_bytes()), "{s}");
    }
    for n in [24, 25] {
        let text = format!("{}1{}", "[".repeat(n), "]".repeat(n));
        assert_eq!(unique_group_json(text.as_bytes()), n == 24);
    }
    assert!(unique("resource-groups", "GetGroupQuery"));
    assert!(!unique("resource-groups", "ListGroups"));
}

#[test]
fn message_errors_follow_token_order() {
    assert!(json::message(br#"{"m":"\ud800\udc00","n":1e999,"s":"\\ud800"}"#).is_ok());
    for (text, msg) in [
        (
            r#"{"x":null,"s":"\ud800"}"#,
            "Use valid Unicode text in a local message.",
        ),
        (
            r#"{"x":null,"x":2}"#,
            "Use one JSON message with non-null fields.",
        ),
        (
            r#"{"x":0,"\u0078":null}"#,
            "Local message object keys must be unique.",
        ),
        ("[1}", "Invalid local message JSON structure."),
        ("{}]", "Use one JSON object per message."),
        ("{", "Invalid local message JSON structure."),
        ("{\"a\":", "Use one JSON message with non-null fields."),
    ] {
        assert_eq!(
            json::message(text.as_bytes()).unwrap_err(),
            Fault::invalid(msg)
        );
    }
    assert_eq!(
        json::message(b"\"\xff\"").unwrap_err().message,
        "Use valid Unicode text in a local message."
    );
    let mut s = format!("[{}0]", "1,".repeat(4094));
    assert!(json::message(s.as_bytes()).is_ok());
    s.insert_str(1, "1,");
    assert_eq!(
        json::message(s.as_bytes()).unwrap_err().message,
        "Local message JSON exceeds the input limit."
    );
    assert!(unique_group_json(s.as_bytes()));
}

#[cfg(feature = "all-services")]
#[test]
fn service_specific_body_checks() {
    let check = |id: &str, name: &str, path: &str, bytes: Vec<u8>| {
        let service = crate::load(id).unwrap();
        let crate::spec::Route::Declared { spec, .. } = service.route(name) else {
            panic!("missing test operation")
        };
        body(
            &service,
            name,
            spec,
            &Request::post(path).body(bytes).unwrap(),
        )
    };
    assert!(check("bedrock", "ListFoundationModels", "/?", vec![]).is_ok());
    assert!(check("bedrock", "ListFoundationModels", "/?x", vec![]).is_err());
    assert!(check("bedrock", "GetFoundationModel", "/", vec![b' ']).is_err());
    assert!(
        check(
            "resource-groups",
            "CreateGroup",
            "/",
            br#"{"x":0,"x":0}"#.to_vec()
        )
        .is_err()
    );
    assert!(check("sesv2", "SendEmail", "/", b"null".to_vec()).is_err());
    assert!(
        check(
            "rekognition",
            "IndexFaces",
            "/",
            vec![b','; MAX_REQUEST_BYTES]
        )
        .is_ok()
    );
    assert_eq!(
        check(
            "rekognition",
            "IndexFaces",
            "/",
            vec![b','; MAX_REQUEST_BYTES + 1]
        )
        .unwrap_err()
        .message,
        "Request structure exceeds the simulator's bounded nesting or size."
    );
}
