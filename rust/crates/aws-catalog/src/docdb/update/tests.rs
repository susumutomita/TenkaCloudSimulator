use super::*;

fn field(k: &str, v: B) -> B {
    B::Doc(vec![(k.into(), v)])
}
fn apply(v: B, d: Doc) -> Result<Doc> {
    let mut w = Work::default();
    parse(&mut w, &v)?.apply(&mut w, d, false)
}

#[test]
fn replacement_preserves_id_and_set_on_insert_only_applies_to_inserts() {
    let source = vec![("_id".into(), B::Long(5))];
    assert_eq!(
        apply(field("x", B::Int(1)), source.clone()).unwrap(),
        vec![("_id".into(), B::Long(5)), ("x".into(), B::Int(1))]
    );
    let mut w = Work::default();
    let spec = parse(&mut w, &field("$setOnInsert", field("a.b", B::Bool(true)))).unwrap();
    assert_eq!(spec.apply(&mut w, source.clone(), false).unwrap(), source);
    assert_eq!(
        spec.apply(&mut w, vec![], true).unwrap(),
        vec![("a".into(), field("b", B::Bool(true)))]
    );
}

#[test]
fn paths_are_numeric_first_then_lexical_and_conflicts_are_rejected() {
    let fields = B::Doc(["a", "10", "2", "01"].map(|k| (k.into(), B::Null)).into());
    let d = apply(field("$set", fields), vec![]).unwrap();
    assert_eq!(
        d.iter().map(|(k, _)| k.as_str()).collect::<Vec<_>>(),
        ["2", "10", "01", "a"]
    );
    let simultaneous = B::Doc(vec![
        ("$inc".into(), field("a.b", B::Int(2))),
        ("$unset".into(), field("a", B::Int(1))),
    ]);
    let e = apply(simultaneous, vec![]).unwrap_err();
    assert_eq!(e.0, 40);
    assert_eq!(
        e.1,
        "Updating the path 'a.b' would create a conflict at 'a'"
    );
    for (k, code) in [("a..b", 56), ("x.$[]", 303), ("x.$field", 52)] {
        assert_eq!(
            apply(field("$set", field(k, B::Null)), vec![])
                .unwrap_err()
                .0,
            code
        );
    }
}

#[test]
fn arrays_preserve_positions_and_reject_excessive_padding() {
    let empty = vec![("a".into(), B::Array(vec![]))];
    let d = apply(field("$set", field("a.2.b", B::Long(8))), empty.clone()).unwrap();
    assert_eq!(
        d[0].1,
        B::Array(vec![B::Null, B::Null, field("b", B::Long(8))])
    );
    let d = apply(field("$unset", field("a.2", B::Null)), d).unwrap();
    assert_eq!(d[0].1, B::Array(vec![B::Null; 3]));
    assert_eq!(
        apply(field("$set", field("a.10001", B::Null)), empty)
            .unwrap_err()
            .0,
        2
    );
    assert_eq!(
        apply(field("$inc", field("a.0.b", B::Int(1))), d)
            .unwrap_err()
            .0,
        28
    );
}

#[test]
fn arithmetic_preserves_types_and_rejects_integer_overflow() {
    use change::calculate;
    assert_eq!(
        calculate(&B::Int(i32::MAX), &B::Int(1), false),
        Some(B::Long(1 << 31))
    );
    assert_eq!(calculate(&B::Long(i64::MIN), &B::Int(-1), true), None);
    assert_eq!(
        calculate(&B::Long(2), &B::Double(0.25), true),
        Some(B::Double(0.5))
    );
    let d = apply(field("$mul", field("n", B::Long(4))), vec![]).unwrap();
    assert_eq!(d[0].1, B::Long(0));
    let d = vec![("n".into(), B::Long(i64::MAX))];
    assert_eq!(
        apply(field("$inc", field("n", B::Int(1))), d)
            .unwrap_err()
            .0,
        2
    );
    assert_eq!(
        apply(field("$inc", field("n", B::Decimal(0, 0))), vec![])
            .unwrap_err()
            .0,
        14
    );
}

#[test]
fn pull_uses_individual_items_and_sets_use_numeric_equality() {
    let contents = B::Array(vec![B::Long(1), B::Double(1.0), B::Int(2)]);
    let d = apply(
        field("$addToSet", field("a", field("$each", contents))),
        vec![],
    )
    .unwrap();
    assert_eq!(d[0].1, B::Array(vec![B::Long(1), B::Int(2)]));
    let d = apply(field("$pull", field("a", field("$gt", B::Int(1)))), d).unwrap();
    assert_eq!(d[0].1, B::Array(vec![B::Long(1)]));
    let d = apply(field("$push", field("a", field("x", B::Int(3)))), d).unwrap();
    let d = apply(field("$pull", field("a", field("x", B::Int(3)))), d).unwrap();
    assert_eq!(d[0].1, B::Array(vec![B::Long(1)]));
    let d = apply(field("$pop", field("a", B::Int(-1))), d).unwrap();
    assert_eq!(d[0].1, B::Array(vec![]));
    assert_eq!(
        apply(
            field("$push", field("a", field("$each", B::Int(1)))),
            vec![]
        )
        .unwrap_err()
        .0,
        14
    );
}
