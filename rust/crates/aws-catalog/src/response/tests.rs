use super::*;
use serde_json::json;

fn fixture(protocol: &str, endpoint: &str) -> Model {
    serde_json::from_value(json!({
        "source":{"package":"botocore","version":"fixture","file":"","license":"","sha256":"0".repeat(64)},
        "metadata":{"apiVersion":"1","endpointPrefix":endpoint,"serviceId":"sample","serviceFullName":"sample","protocol":protocol,"xmlNamespace":{"uri":"sample"}},
        "operations":{"Show":{"http":{"method":"POST","requestUri":"/","responseCode":202},"errors":[],"output":"Out"}},
        "routes":{"Show":{"http":{"method":"POST","requestUri":"/","responseCode":202}}},
        "shapes":{
            "Out":{"type":"structure","members":{
                "Body":{"shape":"Text","locationName":"body"},
                "Content":{"shape":"Text","location":"header","locationName":"Content-TYPE"},
                "Trace":{"shape":"Text","location":"header","locationName":"X-Trace"},
                "Status":{"shape":"Number","location":"statusCode"}
            }},
            "Failed":{"type":"structure","members":{"Message":{"shape":"Text","locationName":"detail"}}},
            "GlacierFault":{"type":"structure","members":{"code":{"shape":"Text"},"type":{"shape":"Text"}}},
            "Text":{"type":"string"},"Blob":{"type":"blob"},"Number":{"type":"integer"},"Document":{"type":"structure","document":true}
        }
    })).unwrap()
}
fn text(s: &str) -> Raw {
    Raw::String(s.into())
}
fn show(m: &Model, fields: Fields) -> Response<Vec<u8>> {
    let response = output(m, "Show", &m.operations["Show"], &fields, "abc");
    assert_eq!(
        response.headers()["content-length"],
        response.body().len().to_string()
    );
    response
}
fn payload(m: &mut Model, kind: &str) {
    let shape = m.shapes.get_mut("Out").unwrap();
    shape.payload = Some("Body".into());
    shape.members.get_mut("Body").unwrap().shape = kind.into();
}
#[test]
fn json_protocol_keeps_http_fields_and_escapes_values() {
    let mut m = fixture("json", "example");
    assert_eq!(content_type(Some(&m)), "application/x-amz-json-1.1");
    m.metadata.json_version = Some("1.0".into());
    let reply = show(
        &m,
        [
            (
                "Body".into(),
                Raw::Object([("innerWire".into(), text("a&b"))].into()),
            ),
            ("Trace".into(), text("ok")),
            ("Status".into(), Raw::Number("206".into())),
        ]
        .into(),
    );
    assert_eq!(reply.status(), 202);
    assert!(!reply.headers().contains_key("X-Trace"));
    assert_eq!(
        reply.headers()["content-type"],
        "application/x-amz-json-1.0"
    );
    assert_eq!(
        reply.body(),
        br#"{"Status":206,"Trace":"ok","body":{"innerWire":"a\u0026b"}}"#
    );
}

#[test]
fn rest_status_and_headers_are_not_body_members() {
    let m = fixture("rest-json", "example");
    for (field, want) in [
        (Raw::Number("100".into()), 100),
        (Raw::Number("599".into()), 599),
        (Raw::Number("600".into()), 202),
        (text("200"), 202),
    ] {
        let reply = show(
            &m,
            [
                ("Status".into(), field),
                ("Trace".into(), Raw::Array(vec![text("a"), Raw::Bool(true)])),
                ("Body".into(), text("界")),
            ]
            .into(),
        );
        assert_eq!(reply.status(), want as u16);
        assert_eq!(reply.headers()["X-Trace"], "[a true]");
        assert_eq!(reply.body(), r#"{"body":"界"}"#.as_bytes());
    }
}

#[test]
fn raw_blob_media_remains_inert() {
    for (service, requested, expected) in [
        ("codeartifact", None, "application/octet-stream"),
        ("codeartifact", Some("application/json"), "application/json"),
        (
            "sample",
            Some("application/octet-stream"),
            "application/octet-stream",
        ),
        ("sample", Some("text/plain"), "application/json"),
        ("sample", Some("application/zip"), "application/json"),
        ("tnb", Some("application/zip"), "application/zip"),
        ("tnb", Some("text/plain"), "text/plain"),
        ("tnb", Some("text/html"), "application/json"),
    ] {
        let mut m = fixture("rest-json", service);
        payload(&mut m, "Blob");
        let mut fields = Fields::from([("Body".into(), text("AP8="))]);
        if let Some(media) = requested {
            fields.insert("Content".into(), text(media));
        }
        let reply = show(&m, fields);
        assert_eq!(reply.headers()["Content-Type"], expected);
        assert_eq!(reply.body(), b"\0\xff");
    }
}

#[test]
fn payload_scalars_and_absent_output() {
    let mut m = fixture("rest-json", "example");
    payload(&mut m, "Text");
    assert_eq!(
        show(&m, [("Body".into(), text("a&b"))].into()).body(),
        b"a&b"
    );
    assert!(
        show(&m, [("Body".into(), text(""))].into())
            .body()
            .is_empty()
    );
    payload(&mut m, "Document");
    assert_eq!(
        show(&m, [("Body".into(), text("a&b"))].into()).body(),
        br#""a\u0026b""#
    );
    m.operations.get_mut("Show").unwrap().output = None;
    assert_eq!(
        show(&m, [("Body".into(), text("ignored"))].into()).body(),
        b"{}"
    );
    for service in ["savingsplans", "trustedadvisor"] {
        m.metadata.endpoint_prefix = service.into();
        assert!(show(&m, Fields::new()).body().is_empty());
    }
}

#[test]
fn exception_field_precedence_and_names() {
    let mut m = fixture("json", "example");
    let fields = [
        ("Message".into(), text("override")),
        ("__type".into(), text("discard")),
        ("limit".into(), Raw::Number("42".into())),
    ]
    .into();
    let reply = error_fields(Some(&m), "Failed", 422, "bad", &fields, "");
    assert_eq!(reply.status(), 422);
    assert_eq!(reply.headers()["x-amzn-errortype"], "Failed");
    assert!(!reply.headers().contains_key("content-length"));
    assert_eq!(
        reply.body(),
        br#"{"Message":"override","__type":"Failed","limit":42}"#
    );
    m.metadata.protocol = "rest-json".into();
    assert_eq!(
        error(Some(&m), "Failed", 400, "bad", "").body(),
        br#"{"Message":"bad"}"#
    );
    m.metadata.endpoint_prefix = "kafka".into();
    assert_eq!(
        error(Some(&m), "Failed", 400, "bad", "").body(),
        br#"{"detail":"bad"}"#
    );
    assert_eq!(
        error(None, "Unknown", 404, "bad", "").body(),
        br#"{"message":"bad"}"#
    );
    assert_eq!(content_type(None), "application/json");
    for (code, side) in [(499, "Client"), (500, "Server")] {
        let reply = error(Some(&m), "GlacierFault", code, "bad", "");
        assert_eq!(
            reply.body(),
            format!(r#"{{"code":"GlacierFault","message":"bad","type":"{side}"}}"#).as_bytes()
        );
    }
}
#[test]
fn query_uses_supplied_request_id_and_xml_envelopes() {
    for protocol in ["query", "ec2"] {
        let m = fixture(protocol, "example");
        let reply = show(&m, [("Body".into(), text("a&b"))].into());
        assert_eq!(reply.headers()["x-amzn-requestid"], "abc");
        let xml = std::str::from_utf8(reply.body()).unwrap();
        assert!(xml.contains("<body>a&amp;b</body>"));
        let reply = error(Some(&m), "Failed", 403, "a&b", "xyz");
        assert_eq!(reply.headers()["x-amzn-requestid"], "xyz");
        assert_eq!(reply.headers()["Content-Type"], "text/xml");
        assert!(
            std::str::from_utf8(reply.body())
                .unwrap()
                .contains("<Message>a&amp;b</Message>")
        );
    }
}
