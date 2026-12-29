use super::*;
use alloc::{format, vec};

fn text(s: &str) -> Value {
    Value::String(s.into())
}
fn object(key: &str, value: Value) -> Value {
    Value::Object(Object::from([(key.into(), value)]))
}
fn call(name: &str, value: Value) -> Value {
    object(&format!("Fn::{name}"), value)
}
fn pair(name: &str, a: Value, b: Value) -> Value {
    call(name, Value::Array(vec![a, b]))
}
fn values() -> Values {
    Values::new(
        BTreeMap::from([
            ("AWS::Region".into(), "us-east-1".into()),
            ("Value".into(), "雪\n".into()),
            ("Nested".into(), "${Missing}".into()),
            ("Index".into(), "1".into()),
        ]),
        BTreeMap::from([("R.Arn".into(), "arn:local".into())]),
    )
}

#[test]
fn nested_values_keep_spelling_and_never_reexpand_substitutions() {
    let mut v = values();
    let select = pair(
        "Select",
        object("Ref", text("Index")),
        call("GetAZs", text("")),
    );
    assert_eq!(v.resolve(&select).unwrap(), text("us-east-1b"));
    let get = pair("GetAtt", text("R"), text("Arn"));
    let parts = pair("Split", text("/"), text("a//雪/"));
    let join = pair("Join", text(":"), parts);
    assert_eq!(v.resolve(&join).unwrap(), text("a::雪:"));
    let sub = call(
        "Sub",
        text("${Value}${!aws:userid}-${R.Arn}${Nested}${!!literal}${!雪}"),
    );
    assert_eq!(
        v.resolve(&sub).unwrap(),
        text("雪\n${aws:userid}-arn:local${Missing}${!literal}${雪}")
    );
    assert_eq!(v.resolve(&get).unwrap(), text("arn:local"));
    assert_eq!(
        v.resolve(&call("Base64", object("Ref", text("Value"))))
            .unwrap(),
        text("6ZuqCg==")
    );
    for source in [
        "${",
        "${Name",
        "${}",
        "${!}",
        "${bad name}",
        "${!a${Name}}",
        "${Name\n}",
        "${Missing}",
        "${雪}",
    ] {
        assert!(v.resolve(&call("Sub", text(source))).is_err());
    }
}

#[test]
fn inactive_operand_shapes_and_index_order_are_checked() {
    let mut v = values();
    let list = Value::Array(vec![text("a"), text("b")]);
    assert_eq!(
        v.resolve(&pair("Select", Value::Number("1".into()), list.clone()))
            .unwrap(),
        text("b")
    );
    for index in [
        "-1",
        "+1",
        "1.0",
        "1e0",
        " 0",
        "00",
        "０",
        "10000",
        "4294967295",
        "9999999999999999999",
    ] {
        let err = v
            .resolve(&pair(
                "Select",
                Value::Number(index.into()),
                object("Ref", text("Missing")),
            ))
            .unwrap_err();
        assert!(err.starts_with("Select index"));
    }
    assert!(v.resolve(&Value::Number("1".into())).is_err());
    for invalid in [
        pair("Select", text("2"), list),
        pair(
            "Select",
            text("0"),
            Value::Array(vec![text("a"), Value::Null]),
        ),
        pair("Join", text(""), Value::Array(vec![Value::Bool(false)])),
        call(
            "Base64",
            pair("Select", text("0"), Value::Array(vec![Value::Bool(true)])),
        ),
        pair("Split", text(""), text("a")),
        call("GetAZs", call("Sub", text("us-east-1"))),
        call("GetAZs", text("nonlocal")),
        call("Unknown", text("x")),
    ] {
        assert!(v.resolve(&invalid).is_err());
    }
    let conditional = call("If", Value::Null);
    assert!(value_intrinsic_shape("Fn::Base64", &conditional).is_ok());
    assert!(value_intrinsic_shape("Fn::GetAZs", &conditional).is_err());
    assert!(gives_list(&call("GetAZs", text(""))));
    assert!(!gives_list(&call("Split", Value::Null)));
}

#[test]
fn byte_and_node_limits_apply_before_expansion() {
    let mut v = values();
    for (size, ok) in [(38_400, true), (38_401, false)] {
        let got = v.resolve(&call("Base64", text(&"x".repeat(size))));
        assert_eq!(got.is_ok(), ok);
        if let Ok(result) = got {
            assert_eq!(result.text().len(), STRING_BYTES);
        }
    }
    assert!(
        v.resolve(&pair("Split", text(","), text(&",".repeat(NODES))))
            .is_err()
    );
    assert!(
        v.resolve(&pair(
            "Join",
            text(&"x".repeat(STRING_BYTES)),
            Value::Array(vec![text("a"), text("b")])
        ))
        .is_err()
    );
    v.refs.insert("V".into(), "a".repeat(25_601));
    assert!(v.resolve(&call("Sub", text("${V}${V}"))).is_err());
    let mut depth = Value::Null;
    for _ in 1..DEPTH {
        depth = Value::Array(vec![depth]);
    }
    assert_eq!(v.resolve(&depth).unwrap(), depth);
    assert!(v.resolve(&Value::Array(vec![depth])).is_err());
    assert!(
        v.resolve(&Value::Array(vec![Value::Bool(false); NODES]))
            .is_err()
    );
    assert!(
        v.resolve(&Value::Array(vec![Value::Bool(false); NODES - 1]))
            .is_ok()
    );
}

#[test]
fn budget_is_shared_across_resolutions_and_counts_json_escaping() {
    assert_eq!(
        text_bytes("雪\u{2028}\u{2029}\u{a0}😀"),
        2 + 3 + 6 + 6 + 2 + 4
    );
    assert_eq!(text_bytes("<>&\u{fffd}\0\t\n\"\\"), 2 + 5 * 6 + 4 * 2);
    let mut v = values();
    v.budget = Budget(12 + 6 + 2 * 6);
    // Split charges its source, both empty parts, and the result list.
    v.resolve(&pair("Split", text(","), text(","))).unwrap();
    assert_eq!(v.budget.0, 30 - (4 + 3 + 3 + 6));
    v.resolve(&text("ab")).unwrap();
    assert_eq!(v.budget.0, 9);
    v.resolve(&text("&")).unwrap();
    assert_eq!(v.budget.0, 0);
    assert_eq!(v.resolve(&Value::Null).unwrap_err(), VALUES_LIMIT_ERROR);
}

#[test]
fn forward_dependencies_resolve_before_users_and_report_cycles() {
    let mut resources = Object::from([
        (
            "A".into(),
            object(
                "Properties",
                Value::Array(vec![
                    call("Sub", text("${C.Arn}${!A}${AWS::Region}")),
                    pair("GetAtt", text("D"), text("Name")),
                    object("Ref", text("C")),
                ]),
            ),
        ),
        ("B".into(), Value::Null),
        (
            "C".into(),
            object("DependsOn", Value::Array(vec![text("D")])),
        ),
        ("D".into(), Value::Null),
    ]);
    assert_eq!(resource_order(&resources).unwrap(), ["D", "C", "A", "B"]);
    resources.insert("D".into(), object("DependsOn", text("A")));
    assert_eq!(
        resource_order(&resources).unwrap_err(),
        "cyclic resource dependency: A"
    );
    for invalid in [
        Value::Null,
        Value::Array(vec![]),
        text("Missing"),
        Value::Bool(true),
    ] {
        resources.insert("D".into(), object("DependsOn", invalid));
        assert!(
            resource_order(&resources)
                .unwrap_err()
                .contains("DependsOn")
        );
    }
}
