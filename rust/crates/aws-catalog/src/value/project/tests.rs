use super::*;
use serde_json::json;
use std::collections::BTreeMap;

fn model() -> Model {
    serde_json::from_value(json!({
        "source":{"package":"botocore","version":"fixture","file":"","sha256":"0".repeat(64),"license":"Apache-2.0"},
        "metadata":{"apiVersion":"1","endpointPrefix":"sample","protocol":"rest-json","serviceFullName":"sample","serviceId":"sample"},
        "routes":{},"operations":{},
        "shapes":{
            "Record":{"type":"structure","required":["Absent"],"members":{
                "Absent":{"shape":"Text"},
                "Title":{"shape":"Text","locationName":"caption"},
                "Header":{"shape":"Text","location":"header","locationName":"X-Title"},
                "Details":{"shape":"Document"},
                "Rows":{"shape":"Rows"},
                "Nested":{"shape":"Record"},
                "When":{"shape":"Clock"},
                "Image":{"shape":"Blob"}
            }},
            "Rows":{"type":"list","member":{"shape":"Values"}},
            "Values":{"type":"map","key":{"shape":"Text"},"value":{"shape":"Count"}},
            "Count":{"type":"long","min":1},
            "Price":{"type":"double"},
            "Text":{"type":"string","min":10},
            "Flag":{"type":"boolean"},
            "Blob":{"type":"blob"},
            "Clock":{"type":"timestamp"},
            "Iso":{"type":"timestamp","timestampFormat":"iso8601"},
            "Document":{"type":"structure","document":true}
        }
    })).unwrap()
}
fn object(s: &str) -> Raw {
    Raw::Object(crate::raw::json_object(s.as_bytes()).unwrap())
}
fn number(s: &str) -> Raw {
    Raw::Number(s.into())
}
fn string(s: &str) -> Raw {
    Raw::String(s.into())
}

#[test]
fn drops_unknown_and_incompatible_members_without_revalidating() {
    let m = model();
    let row = object(
        r#"{
        "Title":"x","Header":"h","extra":1,"Image":"not base64",
        "Rows":[{"negative":-1,"max":9223372036854775807,"overflow":9223372036854775808,"fraction":1.5,"exp":1e1,"string":"1"},false,null,{}],
        "Details":{"extra":1.500,"list":[null,2e-40]},"Nested":{"Title":7},"When":6389
    }"#,
    );
    let expected = object(
        r#"{
        "caption":"x","Header":"h","Image":"not base64",
        "Rows":[{"negative":-1,"max":9223372036854775807},{}],
        "Details":{"extra":1.500,"list":[null,2e-40]},"Nested":{}
    }"#,
    );
    assert_eq!(project(&m, "Record", &row, 0), Some(expected));
    assert_eq!(project(&m, "Document", &Raw::Null, 0), None);
    assert_eq!(
        project(&m, "Document", &number("1e999"), 0),
        Some(number("1e999"))
    );
    assert_eq!(project(&m, "Flag", &string("true"), 0), None);
    assert_eq!(
        project(&m, "Flag", &Raw::Bool(false), 0),
        Some(Raw::Bool(false))
    );
    assert_eq!(project(&m, "Count", &number("-0"), 0), Some(number("0")));
    assert_eq!(project(&m, "Price", &number("1e999"), 0), None);
    for (n, want) in [
        ("0.0000010", "0.000001"),
        ("1e-7", "1e-7"),
        ("1e21", "1e+21"),
        ("1e6", "1000000"),
        ("1000000000000000128", "1000000000000000100"),
        ("1125899906842624.25", "1125899906842624.2"),
    ] {
        assert_eq!(project(&m, "Price", &number(n), 0), Some(number(want)));
    }
}

#[test]
fn timestamps_use_milliseconds_and_the_output_protocol() {
    let mut m = model();
    let when = string("1970-01-01T01:59:59.999999999+02:00");
    let iso = Some(string("1969-12-31T23:59:59.999Z"));
    assert_eq!(project(&m, "Clock", &when, 0), Some(number("-0.001")));
    assert_eq!(project(&m, "Iso", &when, 0), iso);
    for bad in [
        "123",
        "Sun, 06 Nov 1994 08:49:37 GMT",
        "2026-02-29T00:00:00Z",
        "2026-02-28t00:00:00z",
    ] {
        assert_eq!(project(&m, "Clock", &string(bad), 0), None);
    }
    for (source, expected) in [
        ("9999-12-31T23:00:00-01:00", "10000-01-01T00:00:00.000Z"),
        (
            "0000-01-01T0:00:00,1234567890+01:00",
            "-0001-12-31T23:00:00.123Z",
        ),
        ("1970-01-02T00:00:00+24:00", "1970-01-01T00:00:00.000Z"),
    ] {
        assert_eq!(
            project(&m, "Iso", &string(source), 0),
            Some(string(expected))
        );
    }
    for protocol in ["query", "ec2", "rest-xml"] {
        m.metadata.protocol = protocol.into();
        assert_eq!(project(&m, "Clock", &when, 0), iso);
    }
}

#[test]
fn stored_document_can_exceed_input_depth_but_output_is_bounded() {
    let m = model();
    let n = MAX_DEPTH * 2;
    let stored = object(&format!(
        "{}{}{}",
        r#"{"Nested":"#.repeat(n),
        r#"{"Title":"beyond"}"#,
        "}".repeat(n)
    ));
    let mut expected = Raw::Object(BTreeMap::new());
    for _ in 0..n {
        expected = Raw::Object(BTreeMap::from([("Nested".into(), expected)]))
    }
    assert_eq!(project(&m, "Record", &stored, 0), Some(expected));
    assert_eq!(
        project(&m, "Text", &string("edge"), n),
        Some(string("edge"))
    );
    assert!(project(&m, "Text", &string("edge"), n + 1).is_none());
}
