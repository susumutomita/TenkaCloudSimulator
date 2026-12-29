use super::*;
use serde_json::json;

fn shape(kind: &str) -> Shape {
    serde_json::from_value(json!({"type":kind})).unwrap()
}

fn parse(kind: &str, raw: Raw) -> Result<Canonical, String> {
    scalar(&shape(kind), &raw, "A.B").map_err(|e| e.message)
}

#[test]
fn text_limits_count_runes_before_enum_and_pattern() {
    let mut s = shape("string");
    s.min = Some(2.);
    s.max = Some(3.);
    s.choices = vec!["A界".into(), "AB".into()];
    s.pattern = Some("A[A-Z]".into());
    for (value, message) in [
        ("界", "Key must be at least 2 characters."),
        ("ABCD", "Key must be at most 3 characters."),
        ("AC", "Key must be one of A界, AB."),
        ("A界", "Key does not match the official pattern."),
    ] {
        assert_eq!(string(&s, value, "Key").unwrap_err().message, message);
    }
    string(&s, "AB", "Key").unwrap();
    assert_eq!(
        parse("string", Raw::InvalidUtf8).unwrap_err(),
        "A.B must be valid UTF-8."
    );
    assert_eq!(
        parse("string", Raw::String("�".into())).unwrap(),
        Canonical::String("�".into())
    );
}

#[test]
fn integer_and_range() {
    assert_eq!(
        parse("integer", Raw::String("+008".into())).unwrap(),
        Canonical::Integer(8)
    );
    assert_eq!(
        parse("long", Raw::Number(i64::MIN.to_string())).unwrap(),
        Canonical::Integer(i64::MIN)
    );
    for text in ["1.0", "1e2", "1_0", "0x2", "9223372036854775808"] {
        assert_eq!(
            parse("integer", Raw::Number(text.into())).unwrap_err(),
            "Expected an integer for A.B."
        );
    }
    let mut s = shape("long");
    s.max = Some(1e6);
    assert_eq!(
        scalar(&s, &Raw::Number("1000001".into()), "N")
            .unwrap_err()
            .message,
        "N must be at most 1e+06."
    );
    assert_eq!(
        parse("boolean", Raw::Bool(true)).unwrap(),
        Canonical::Bool(true)
    );
    assert_eq!(
        parse("boolean", Raw::String("true".into())).unwrap_err(),
        "Expected a boolean for A.B."
    );
}

#[test]
fn floating_lexemes_and_rounding() {
    for (s, v) in [
        ("1_0.5e+0_1", 105.),
        ("0x_1.8p+1", 3.),
        ("-0x.4p0", -0.25),
        ("0X1p-1074", f64::from_bits(1)),
        ("0x1p-1075", 0.),
        ("0x1.00000000000008p0", 1.),
        ("0x1.00000000000008001p0", 1. + f64::EPSILON),
    ] {
        assert_eq!(
            parse("double", Raw::String(s.into())).unwrap(),
            Canonical::Float(v),
            "{s}"
        );
    }
    for s in [
        "1__2", "_0", "1_e2", "0x1", "NaN", "-inf", "1e999", "0x1p1024",
    ] {
        assert_eq!(
            parse("float", Raw::String(s.into())).unwrap_err(),
            "Expected a finite number for A.B."
        );
    }
    assert_eq!(
        parse("float", Raw::Bool(true)).unwrap_err(),
        "Expected a number for A.B."
    );
}

#[test]
fn blob_rules_apply_to_decoded_bytes() {
    let mut s = shape("blob");
    s.min = Some(1.);
    s.max = Some(1.);
    let call = |text: &str| scalar(&s, &Raw::String(text.into()), "X");
    assert_eq!(call("Z\rg=\n=").unwrap(), Canonical::Blob(vec![102]));
    assert_eq!(call("Zh==").unwrap(), Canonical::Blob(vec![102]));
    assert_eq!(
        call("Zg").unwrap_err().message,
        "Expected base64 text for X."
    );
    assert_eq!(
        call("").unwrap_err().message,
        "X must have at least 1 elements or bytes."
    );
    assert_eq!(
        call("Zm8=").unwrap_err().message,
        "X must have at most 1 elements or bytes."
    );
}

#[test]
fn dates_preserve_nanoseconds_epoch_rounds_milliseconds() {
    for (s, nanos) in [
        ("1970-01-01T01:00:00.1234567891+01:00", 123456789),
        ("1970-01-01T1:00:00,12+0100", 120000000),
        ("1969-12-31T23:59:59Z", -1000000000),
        ("Thu, 01 Jan 1970 00:00:00 GMT", 0),
        ("Thu, 01 Jan 1970 00:00:00.25 UTC", 250000000),
        ("0.0005", 1000000),
        ("0.9995", 1000000000),
    ] {
        let Canonical::Timestamp(t) = parse("timestamp", Raw::String(s.into())).unwrap() else {
            panic!()
        };
        assert_eq!(t.unix_timestamp_nanos(), nanos, "{s}");
    }
    for raw in [
        Raw::String("-1".into()),
        Raw::String("NaN".into()),
        Raw::Number("1e999".into()),
        Raw::Number("253402300800".into()),
    ] {
        assert_eq!(
            parse("timestamp", raw).unwrap_err(),
            "Expected epoch seconds for A.B."
        );
    }
    for s in [
        "1e999",
        "2019-02-29T01:02:03Z",
        "1970-01-01",
        "Thu, 01-Jan-70 00:00:00 GMT",
    ] {
        assert_eq!(
            parse("timestamp", Raw::String(s.into())).unwrap_err(),
            "Expected a timestamp for A.B."
        );
    }
}
