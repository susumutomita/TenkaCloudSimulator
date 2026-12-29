use super::*;
use crate::{
    model::{Model, Operation},
    raw::Raw,
};
use serde_json::json;

fn route(method: &str, path: &str) -> Route {
    Route::parse(
        "Example",
        &Http {
            method: method.into(),
            request_uri: path.into(),
            response_code: None,
        },
    )
}
#[test]
fn greedy_tail_escaped_labels_and_query_literals() {
    let r = route(
        "GET",
        "/portals/{arn+}/browserSettings/{id}/?format=json&tag",
    );
    assert_eq!(r.literals, 4);
    let check = |path: &str| r.matches(&Bindings::new(&Request::get(path).body(vec![]).unwrap()));
    let labels = check("/portals/a%2Fb//z+/browserSettings/c%2Bd/?tag&tag=2&format=json").unwrap();
    assert_eq!(labels["arn"], "a/b//z+");
    assert_eq!(labels["id"], "c+d");
    for path in [
        "/portals/browserSettings/c/?tag&format=json",
        "/portals/a/browserSettings/c?tag&format=json",
        "/portals/a/browserSettings//?tag&format=json",
        "/portals/a/browserSettings/c/?tag&format=json&format=json",
        "/portals/a/browserSettings/c/?format=json",
    ] {
        assert!(check(path).is_none(), "{path}");
    }
}
#[test]
fn exact_method_empty_segments_and_query_decode() {
    let b = Request::get("/a//b?x=a+b&x=%2B&bad=%&semi=a;b")
        .body(vec![])
        .unwrap();
    let parsed = Bindings::new(&b);
    assert_eq!(parsed.query["x"], ["a b", "+"]);
    assert_eq!(parsed.query.len(), 1);
    assert!(route("GET", "/a/b").matches(&parsed).is_none());
    assert!(
        route("POST", "/")
            .matches(&Bindings::new(&Request::get("/").body(vec![]).unwrap()))
            .is_none()
    );
    assert!(
        route("GET", "/")
            .matches(&Bindings::new(&Request::get("/").body(vec![]).unwrap()))
            .is_some()
    );
}

fn fixture() -> (Model, Operation) {
    let model=serde_json::from_value(json!({
 "source":{"package":"botocore","version":"1","file":"test","sha256":"","license":"fixture"},
 "metadata":{"apiVersion":"1","endpointPrefix":"test","protocol":"rest-json","serviceFullName":"Example","serviceId":"test"},
 "routes":{},"operations":{},
 "shapes":{
  "Input":{"type":"structure","members":{
   "Id":{"shape":"Num","location":"uri","locationName":"id"},
   "Flag":{"shape":"Bool","location":"querystring","locationName":"flag"},
   "Page":{"shape":"Num","location":"querystring"},
   "Header":{"shape":"Nums","location":"header","locationName":"X-Test"},
   "When":{"shape":"Date","location":"header"},
   "Value":{"shape":"Text","location":"header","jsonvalue":true},
   "Items":{"shape":"Nums","location":"querystring"},
   "Body":{"shape":"Text","locationName":"body"},
   "Tags":{"shape":"Map","location":"querystring"},
   "Metadata":{"shape":"Map","location":"headers","locationName":"X-Meta-"}
  }},
  "Num":{"type":"integer"},"Bool":{"type":"boolean"},"Date":{"type":"timestamp"},
  "Text":{"type":"string"},"Blob":{"type":"blob"},"Map":{"type":"map"},
  "Nums":{"type":"list","member":{"shape":"Num"}}
 }})).unwrap();
    let op = serde_json::from_value(
        json!({"input":"Input","http":{"method":"POST","requestUri":"/{id}?fixed"},"errors":[]}),
    )
    .unwrap();
    (model, op)
}
#[test]
fn raw_values_remain_available_for_shape_validation() {
    let (m, o) = fixture();
    let request = Request::post("/7?fixed&flag=true&Items=1&Items=-3&Page=01")
        .header("x-test", "1, 02,3")
        .header("x-test", "ignored")
        .header("value", "e30=")
        .header("when", "Sun, 06 Nov 1994 08:49:37 GMT")
        .body(vec![])
        .unwrap();
    let out = input(
        &m,
        &o,
        &request,
        &[("id".into(), "7".into())].into(),
        br#"{"body":"sample"}"#,
    )
    .unwrap();
    assert_eq!(out["Id"], Raw::Number("7".into()));
    assert_eq!(out["Flag"], Raw::Bool(true));
    assert_eq!(out["Page"], Raw::Number("01".into()));
    assert_eq!(
        out["Header"],
        Raw::Array(["1", "02", "3"].map(|n| Raw::Number(n.into())).into())
    );
    assert_eq!(
        out["Items"],
        Raw::Array(["1", "-3"].map(|n| Raw::Number(n.into())).into())
    );
    assert_eq!(out["When"], Raw::String("1994-11-06T08:49:37Z".into()));
    assert_eq!(out["Value"], Raw::String("{}".into()));
    assert_eq!(out["body"], Raw::String("sample".into()));
}
#[test]
fn official_locations_and_unsupported_maps() {
    let (m, o) = fixture();
    for (path, header, body, message) in [
        (
            "/?Page=a&Page=b",
            None,
            "",
            "Query parameter Page must appear once.",
        ),
        ("/?other", None, "", "Unknown query parameter other."),
        (
            "/",
            None,
            r#"{"Body":"x"}"#,
            "Member Body must be sent in its official HTTP location.",
        ),
        (
            "/",
            None,
            r#"{"extra":1}"#,
            "Unknown member extra is not part of the official input shape.",
        ),
        (
            "/",
            Some(("Value", "?")),
            "",
            "Header Value must be base64 JSON.",
        ),
        (
            "/",
            Some(("X-Meta-Key", "a")),
            "",
            "Prefixed header maps are not supported by the simulator.",
        ),
        (
            "/?Tags",
            None,
            "",
            "Query-string maps are not supported by the simulator.",
        ),
    ] {
        let mut req = Request::post(path);
        if let Some((name, value)) = header {
            req = req.header(name, value)
        }
        let err = input(
            &m,
            &o,
            &req.body(vec![]).unwrap(),
            &BTreeMap::new(),
            body.as_bytes(),
        )
        .unwrap_err();
        assert_eq!(err.message, message);
        if message.contains("maps") {
            assert_eq!(err.kind, "unsupported")
        }
    }
}
#[test]
fn payload_whitespace_and_absent_input() {
    let (mut m, mut o) = fixture();
    m.shapes.get_mut("Input").unwrap().payload = Some("Body".into());
    let call = |m: &Model, o: &Operation, body: &[u8]| {
        input(
            m,
            o,
            &Request::post("/").body(vec![]).unwrap(),
            &BTreeMap::new(),
            body,
        )
    };
    assert!(call(&m, &o, b" ").unwrap().is_empty());
    m.shapes
        .get_mut("Input")
        .unwrap()
        .members
        .get_mut("Body")
        .unwrap()
        .shape = "Blob".into();
    assert_eq!(
        call(&m, &o, b" ").unwrap()["Body"],
        Raw::String("IA==".into())
    );
    o.input = None;
    assert!(call(&m, &o, b" ").unwrap().is_empty());
    assert_eq!(
        call(&m, &o, b"{}").unwrap_err().message,
        "This operation does not accept a request body."
    );
}
#[test]
fn legacy_and_fractional_http_dates() {
    let (m, _) = fixture();
    for (source, expected) in [
        ("Sun, 06 Nov 1994 8:49:37 GMT", "1994-11-06T08:49:37Z"),
        (
            "Tue, 06 Nov 1994 08:49:37.0012000009 GMT",
            "1994-11-06T08:49:37.0012Z",
        ),
        ("Sunday, 06-Nov-69 08:49:37 UTC", "1969-11-06T08:49:37Z"),
        ("Tue nov  6 08:49:37,10 1962", "1962-11-06T08:49:37.1Z"),
        (
            "Tue, 29 Feb 1993 08:49:37 GMT",
            "Tue, 29 Feb 1993 08:49:37 GMT",
        ),
    ] {
        assert_eq!(
            scalar(&m, "Date", source, "header"),
            Raw::String(expected.into())
        );
        assert_eq!(
            scalar(&m, "Date", source, "querystring"),
            Raw::String(source.into())
        );
    }
}
#[test]
fn malformed_utf8_is_distinct_from_valid_replacement_character() {
    let (mut model, op) = fixture();
    let shape = model.shapes.get_mut("Input").unwrap();
    shape.members.get_mut("Id").unwrap().shape = "Text".into();
    shape.members.get_mut("Page").unwrap().shape = "Text".into();
    shape.payload = Some("Body".into());
    let call = |path: &str, value: &str, body: &[u8]| {
        let req = Request::post(path)
            .header("Value", value)
            .body(vec![])
            .unwrap();
        let labels = Route::parse("", &op.http)
            .matches(&Bindings::new(&req))
            .unwrap();
        input(&model, &op, &req, &labels, body)
    };
    for (path, header, body, key) in [
        ("/%ff?fixed", "", b"".as_slice(), "Id"),
        ("/x?fixed&Page=%ff", "", b"", "Page"),
        ("/x?fixed", "/w==", b"", "Value"),
        ("/x?fixed", "", b"\xff", "Body"),
    ] {
        assert_eq!(call(path, header, body).unwrap()[key], Raw::InvalidUtf8);
    }
    assert_eq!(
        call("/%ff?fixed&Page=%ff&unknown", "/w==", b"\xff")
            .unwrap_err()
            .message,
        "Unknown query parameter unknown."
    );
    let valid = call("/%ef%bf%bd?fixed&Page=%EF%BF%BD", "77+9", "�".as_bytes()).unwrap();
    for field in ["Id", "Page", "Value", "Body"] {
        assert_eq!(valid[field], Raw::String("�".into()));
    }
}
#[test]
fn query_field_limit_counts_empty_fields_before_decoding() {
    let route = route("GET", "/?required");
    for fields in [10_000, 10_001] {
        let req = Request::get(format!("/?required{}", "&".repeat(fields - 1)))
            .body(vec![])
            .unwrap();
        assert_eq!(
            route.matches(&Bindings::new(&req)).is_some(),
            fields == 10_000
        );
    }
}

#[test]
fn malformed_list_elements_are_deferred_individually() {
    let (mut model, op) = fixture();
    model
        .shapes
        .get_mut("Nums")
        .unwrap()
        .member
        .as_mut()
        .unwrap()
        .shape = "Text".into();
    let req = Request::post("/x?fixed&Items=%ff&Items=middle&Items=%fe")
        .header("X-Test", b"\xff, middle, \xfe".as_slice())
        .body(vec![])
        .unwrap();
    let items = input(&model, &op, &req, &BTreeMap::new(), b"").unwrap();
    for key in ["Header", "Items"] {
        assert_eq!(
            items[key],
            Raw::Array(vec![
                Raw::InvalidUtf8,
                Raw::String("middle".into()),
                Raw::InvalidUtf8
            ])
        );
    }
}
