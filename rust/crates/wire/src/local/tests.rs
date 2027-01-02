use super::*;

#[test]
fn terminal_strict_json() {
    for raw in [
        "",
        "   ",
        "[]",
        r#"{"Type":"x","type":"y"}"#,
        r#"{"type":"x","t\u0079pe":"y"}"#,
        "{} {}",
        r#"{"a":[1,]}"#,
        r#"{"a":{"b":1,"B":2}}"#,
        r#"{"a":"#,
        r#"{"a":1e}"#,
        r#"{"a":[{"İ":null,"i":false}]}"#,
        r#"{"a":"\q"}"#,
    ] {
        assert!(!terminal_json(raw.as_bytes()), "{raw}");
    }
    assert!(!terminal_json(b"{\"x\":\"\xff\"}"));
    for raw in [
        r#"{"type":"resize","rows":24,"cols":80}"#,
        r#"{"a":[1,true,null,{"b":"x"}]}"#,
        r#"{"a":[]}"#,
        r#"{"a":{}}"#,
        r#" {"n":1e99000,"m":-0.005} "#,
        r#"{"a":[{"k":1},{"K":1}]}"#,
    ] {
        assert!(terminal_json(raw.as_bytes()), "{raw}");
    }
}

#[test]
fn terminal_raw_and_depth_limits_include_whitespace_and_leaf() {
    let mut bytes = b"{}".to_vec();
    bytes.resize(12_000, b' ');
    assert!(terminal_json(&bytes));
    bytes.push(b' ');
    assert!(!terminal_json(&bytes));
    let nested = |n| format!("{{\"a\":{}0{}}}", "[".repeat(n), "]".repeat(n));
    assert!(terminal_json(nested(7).as_bytes()));
    assert!(!terminal_json(nested(8).as_bytes()));
    assert!(!terminal_json(nested(9).as_bytes()));
}

#[test]
fn scalar_checks_preserve_valid_pairs_and_escaped_literals() {
    for value in [
        r#""\ud83d\ude80""#,
        r#""\\ud800""#,
        r#""\"quoted\"""#,
        r#""🚀""#,
    ] {
        assert!(valid_unicode_escapes(value.as_bytes()));
        let raw = format!("{{\"title\":{value}}}");
        assert_eq!(
            terminal_document(raw.as_bytes()).unwrap().as_ref(),
            raw.as_bytes()
        );
    }
    for value in [
        r#""\u12""#,
        r#""\u12xz""#,
        r#""\ud800""#,
        r#""\udc00""#,
        r#""\ud800\u0041""#,
        r#""\ud800\ud801""#,
        r#""\ud800\uxxxx""#,
        r#""unterminated"#,
        "\"trailing\\",
    ] {
        assert!(!valid_unicode_escapes(value.as_bytes()), "{value}");
    }
    assert!(valid_unicode_escapes(b"not-json"));
    assert!(valid_unicode_escapes(b"\"\xff\""));
    assert!(!terminal_json(br#"{"\udfff":1,"\ufffd":2}"#));
}

fn request(body: &[u8]) -> Request<Vec<u8>> {
    Request::post("/")
        .header(header::CONTENT_TYPE, "application/json")
        .body(body.to_vec())
        .unwrap()
}

#[test]
fn required_fields_are_exact_and_nonempty() {
    let raw = br#"{"body":"\ud800","title":"\ud83d\ude80"}"#;
    let req = request(raw);
    let names = ["title", "body"];
    let values = local_text_fields(&req, raw.len(), &names).unwrap();
    assert_eq!(values["body"], "\u{fffd}");
    assert_eq!(values["title"], "🚀");
    assert!(local_text_fields(&req, raw.len() - 1, &names).is_none());
    for body in [
        r#"{"body":"","title":"x"}"#,
        r#"{"Body":"x","title":"x"}"#,
        r#"{"title":"x","t\u0069tle":"y"}"#,
        r#"{"title":"x","body":false}"#,
        r#"{"title":"x","body":"x","extra":"x"}"#,
        r#"{"title":"x","body":"x"} {}"#,
        r#"{"title":"x"}"#,
        "[]",
        "",
    ] {
        assert!(
            local_text_fields(&request(body.as_bytes()), 1024, &names).is_none(),
            "{body}"
        );
    }
    assert!(
        local_text_fields(
            &request(b"{\"body\":\"\xff\",\"title\":\"x\"}"),
            1024,
            &names
        )
        .is_none()
    );
}

#[test]
fn media_parameters_and_bodyless_requests() {
    for media_type in [
        "APPLICATION/JSON; charset=UTF-8;",
        "application/json; q=\"x;y\"; Q=\"x;y\"",
        "application/json; a = \"\" ",
        "application/json; filename*=utf-8''caf%C3%A9",
    ] {
        assert!(media::json(media_type.as_bytes()).is_some(), "{media_type}");
    }
    for media_type in [
        "",
        "text/json",
        "application/json; charset",
        "application/json; x=1; X=2",
        "application/json; x=\"",
        "application/json;;",
        "application/json; x=1 y=2",
    ] {
        assert!(media::json(media_type.as_bytes()).is_none(), "{media_type}");
    }
    let mut req = request(br#"{"fixture":"x"}"#);
    req.headers_mut().remove(header::CONTENT_TYPE);
    assert!(local_text_fields(&req, 1024, &["fixture"]).is_none());
    for _ in 0..2 {
        req.headers_mut()
            .append(header::CONTENT_TYPE, "application/json".parse().unwrap());
    }
    assert!(local_text_fields(&req, 1024, &["fixture"]).is_none());
    assert!(local_text_fields(&req, 0, &[]).is_none());
    req.body_mut().clear();
    assert!(local_text_fields(&req, 0, &[]).is_some());
    req.headers_mut()
        .insert(header::CONTENT_ENCODING, "".parse().unwrap());
    assert!(local_text_fields(&req, 0, &[]).is_none());
}

#[test]
fn local_actor_requires_an_undelegated_session() {
    let mut headers = HeaderMap::new();
    assert!(!local_actor_request(&headers, true, false));
    assert!(!local_actor_request(&headers, false, true));
    for name in ["authorization", "x-amz-security-token"] {
        headers.insert(name, "".parse().unwrap());
        assert!(!local_actor_request(&headers, false, false));
        headers.remove(name);
    }
    headers.append("x-simulator-principal", "student".parse().unwrap());
    assert!(local_actor_request(&headers, false, false));
    headers.append("x-simulator-principal", "student".parse().unwrap());
    assert!(!local_actor_request(&headers, false, false));
}
