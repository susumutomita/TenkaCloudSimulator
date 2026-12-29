use super::*;
use alloc::{format, vec};

fn s(text: &str) -> Value {
    Value::String(text.into())
}
fn obj(key: &str, raw: Value) -> Value {
    Value::Object(Object::from([(key.into(), raw)]))
}
fn call(key: &str, args: Vec<Value>) -> Value {
    obj(key, Value::Array(args))
}
fn equals(a: Value, b: Value) -> Value {
    call("Fn::Equals", vec![a, b])
}
fn choose(yes: Value, no: Value) -> Value {
    call("Fn::If", vec![s("Use"), yes, no])
}

#[test]
fn cached_alias_height_counts_towards_the_bound() {
    let mut defs = Object::from([("A00".into(), equals(s("yes"), s("yes")))]);
    for i in 1..=DEPTH {
        defs.insert(
            format!("A{i:02}"),
            obj("Condition", s(&format!("A{:02}", i - 1))),
        );
        if i < DEPTH {
            assert!(values(&defs, &Strings::new()).unwrap()[&format!("A{i:02}")]);
        }
    }
    assert_eq!(
        values(&defs, &Strings::new()).unwrap_err(),
        "condition depth exceeds 32"
    );
    let cycle = Object::from([
        ("A".into(), obj("Condition", s("B"))),
        ("B".into(), call("Fn::Not", vec![obj("Condition", s("A"))])),
    ]);
    assert_eq!(
        values(&cycle, &Strings::new()).unwrap_err(),
        "condition cycle"
    );
}
#[test]
fn false_operands_do_not_short_circuit_validation() {
    let condition = |item| values(&Object::from([("Test".into(), item)]), &Strings::new());
    let no = equals(s("0"), s("0.0"));
    assert!(!condition(no.clone()).unwrap()["Test"]);
    let invalid = equals(obj("Ref", s("Missing")), s("x"));
    assert_eq!(
        condition(call("Fn::And", vec![no.clone(), invalid])).unwrap_err(),
        "unknown condition Ref"
    );
    for expr in [
        Value::Bool(true),
        call("Fn::Or", vec![no.clone(); 2]),
        call("Fn::And", vec![no.clone(); 11]),
        call("Fn::Not", vec![no; 2]),
    ] {
        assert!(condition(expr).is_err());
    }
}
#[test]
fn rule_condition_and_each_assertion_are_independent() {
    let definition = |kind| Object::from([("P".into(), obj("Type", s(kind)))]);
    let refs = Strings::from([("P".into(), "deploy".into())]);
    let rule = |value| {
        let assertions = vec![
            obj("Assert", equals(s("a"), s("a"))),
            obj("Assert", equals(s("x"), s("y"))),
        ];
        Object::from([(
            "Gate".into(),
            Value::Object(Object::from([
                ("RuleCondition".into(), equals(obj("Ref", s("P")), s(value))),
                ("Assertions".into(), Value::Array(assertions)),
            ])),
        )])
    };
    check_rules(&rule("deploy"), &definition("String"), &refs, false).unwrap();
    check_rules(&rule("skip"), &definition("String"), &refs, true).unwrap();
    assert_eq!(
        check_rules(&rule("deploy"), &definition("String"), &refs, true).unwrap_err(),
        "rule Gate assertion 2 failed"
    );
    assert_eq!(
        check_rules(
            &rule("skip"),
            &definition("AWS::SSM::Parameter::Value<String>"),
            &refs,
            false
        )
        .unwrap_err(),
        "unknown condition Ref"
    );
}

#[test]
fn no_value_prunes_direct_if_arms_only() {
    let absent = obj("Ref", s("AWS::NoValue"));
    let option = choose(s("keep"), absent.clone());
    let input = Value::Object(Object::from([
        ("Field".into(), option.clone()),
        (
            "List".into(),
            Value::Array(vec![Value::Null, option.clone()]),
        ),
    ]));
    let disabled = Flags::from([("Use".into(), false)]);
    assert_eq!(
        select(&input, &disabled).unwrap(),
        Some(obj("List", Value::Array(vec![Value::Null])))
    );
    assert_eq!(select(&option, &disabled).unwrap(), None);
    assert!(select(&absent, &disabled).is_err());
    assert_eq!(
        select(&option, &Flags::from([("Use".into(), true)])).unwrap(),
        Some(s("keep"))
    );
    for inactive in [
        obj("Fn::Unknown", s("x")),
        obj("Fn::GetAtt", s(".Arn")),
        obj("Ref", Value::Null),
        Value::Number("NaN".into()),
        Value::String("x".repeat(STRING_BYTES + 1)),
        Value::Array(vec![Value::Null; NODES]),
    ] {
        assert!(select(&choose(inactive, s("safe")), &disabled).is_err());
    }
}
#[test]
fn disabled_resources_may_only_be_referenced_in_inactive_branches() {
    let resources = Object::from([("Db".into(), obj("Type", s("AWS::RDS::DBInstance")))]);
    let inactive = Flags::from([("Db".into(), false)]);
    let refs = Strings::new();
    let attr = obj("Fn::Sub", s("host=${Db.Endpoint.Address} ${!Skip.Me}"));
    links(&attr, &resources, &refs, &inactive, false).unwrap();
    assert!(links(&attr, &resources, &refs, &inactive, true).is_err());
    assert!(
        links(
            &obj("Ref", s("Missing")),
            &resources,
            &refs,
            &inactive,
            false
        )
        .is_err()
    );
    assert!(
        links(
            &obj("Fn::GetAtt", s("Db.Arn")),
            &resources,
            &refs,
            &inactive,
            false
        )
        .is_err()
    );
    dependency(&s("Db"), &resources, &inactive, false).unwrap();
    assert!(dependency(&s("Db"), &resources, &inactive, true).is_err());
    assert!(dependency(&Value::Array(vec![]), &resources, &inactive, false).is_err());
}
