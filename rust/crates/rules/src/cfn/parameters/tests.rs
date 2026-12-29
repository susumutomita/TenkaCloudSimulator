use super::*;
use alloc::vec;
fn s(text: &str) -> Value {
    Value::String(text.into())
}
fn one(entries: &[(&str, Value)]) -> Object {
    Object::from([(
        "Input".into(),
        Value::Object(
            entries
                .iter()
                .map(|(k, v)| ((*k).into(), v.clone()))
                .collect(),
        ),
    )])
}
#[test]
fn exact_decimal_constraints_and_original_spelling() {
    let n = |text: &str| parse(text).unwrap();
    assert_eq!(n("-0.0"), n("0e+308"));
    assert_eq!(n("1.0"), n("10e-1"));
    assert_eq!(n("0.001200"), n("12E-4"));
    assert!(n("-1.2") < n("-1.19"));
    assert!(n("9007199254740993") > n("9007199254740992"));
    for invalid in [
        "", "1.", "-01", "NaN", "true", ".1", "1e309", "-1e-309", "+1", "1_0", "0e1e2",
    ] {
        assert!(parse(invalid).is_err())
    }
    let defs = one(&[
        ("Type", s("Number")),
        ("AllowedValues", Value::Array(vec![s("1e0")])),
        ("Default", Value::Number("1.00".into())),
    ]);
    assert_eq!(
        check(&defs, &Strings::new(), true).unwrap()["Input"],
        "1.00"
    );
    assert_eq!(
        check(
            &defs,
            &Strings::from([("Input".into(), "1.0001".into())]),
            true
        )
        .unwrap_err(),
        "parameter Input: value not in AllowedValues"
    );
}
#[test]
fn constraints_are_byte_based_and_defaults_checked_even_if_overridden() {
    let defs = one(&[
        ("Type", s("String")),
        ("Default", s("界")),
        ("MaxLength", s("2")),
    ]);
    let supplied = Strings::from([("Input".into(), "ok".into())]);
    assert_eq!(
        check(&defs, &supplied, true).unwrap_err(),
        "parameter Input: default violates constraints"
    );
    let defs = one(&[
        ("Type", s("String")),
        ("AllowedPattern", s("^tc-[a-z0-9]+(-[a-z0-9]+)+$")),
    ]);
    assert!(check(&defs, &Strings::new(), false).unwrap().is_empty());
    assert!(check(&defs, &Strings::new(), true).is_err());
    assert!(!check(&defs, &supplied, true).unwrap_err().contains("ok"));
    let supplied = Strings::from([("Input".into(), "tc-work-1".into())]);
    assert_eq!(check(&defs, &supplied, true).unwrap(), supplied);
}
#[test]
fn anchored_patterns_and_ascii_perl_classes() {
    assert!(pattern::compile(r"\d{2}").unwrap().is_match("12"));
    assert!(!pattern::compile(r"\d{2}").unwrap().is_match("１２"));
    assert!(!pattern::compile(r"abc|xyz").unwrap().is_match("abcd"));
    assert!(pattern::compile(r"\Qabc").is_none());
    assert!(pattern::compile(r"\Q(a+b)\E").unwrap().is_match("(a+b)"));
    assert!(pattern::compile(r"\bABC\b").unwrap().is_match("ABC"));
    for (pattern, literal) in [
        (r"\p{Greek}", "Ω"),
        ("[[]", "["),
        ("[[:alpha:]]+", "x"),
        ("x{01}", "x{01}"),
        ("a+?", "aaa"),
        ("[a&&b]", "&"),
    ] {
        assert!(
            pattern::compile(pattern).unwrap().is_match(literal),
            "{pattern}"
        );
    }
    for invalid in ["a++", "[", r"(a)\1", "x{1001}", "(?x)ok"] {
        assert!(pattern::compile(invalid).is_none());
    }
}
#[test]
fn ssm_checks_apply_to_unversioned_keys_before_resolution() {
    let kind = "AWS::SSM::Parameter::Value<AWS::EC2::Image::Id>";
    let defs = one(&[("Type", s(kind)), ("Default", s("/aws/service/ami"))]);
    let supplied = check(&defs, &Strings::new(), true).unwrap();
    assert_eq!(ssm_requests(&defs, &supplied), supplied);
    for bad in ["/bad:1", "/a//b", "/bad/", "/"] {
        assert!(!ssm_key(bad))
    }
    assert!(ssm_string("line\n\t界"));
    assert!(!ssm_string("\u{fffe}"));
    assert!(!ssm_string(&"x".repeat(4097)));
    assert!(
        check(
            &one(&[("Type", s(kind)), ("NoEcho", Value::Bool(true))]),
            &supplied,
            true
        )
        .is_err()
    );
}
