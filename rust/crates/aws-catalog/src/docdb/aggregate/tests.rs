use super::*;
fn one(name: &str, v: B) -> B {
    B::Doc(vec![(name.into(), v)])
}
fn string(s: &str) -> B {
    B::String(s.into())
}
fn run(stages: &[B], mut docs: Vec<Doc>) -> Result<Vec<Doc>> {
    let mut w = Work::default();
    let plan = parse(&mut w, stages)?;
    if let Some(q) = &plan.query {
        docs.retain(|d| q.matches(&mut w, d))
    }
    plan.run(&mut w, docs)?
        .iter()
        .map(|bytes| bson::decode(bytes))
        .collect()
}

#[test]
fn array_paths_skip_non_documents_and_missing_values() {
    let mut w = Work::default();
    let root = vec![(
        "a".into(),
        B::Array(vec![
            one("b", B::Int(1)),
            B::Null,
            one("c", B::Int(2)),
            B::Array(vec![one("b", B::Int(3))]),
        ]),
    )];
    let paths = B::Array(vec![
        string("$$CURRENT.a.b"),
        string("$absent"),
        one("$literal", string("$a")),
    ]);
    let expr = expression(&mut w, &paths).unwrap();
    assert_eq!(
        expr.eval(&mut w, &root),
        B::Array(vec![B::Array(vec![B::Int(1)]), B::Null, string("$a")])
    );
    assert_eq!(
        expression(&mut w, &one("x", string("$missing")))
            .unwrap()
            .eval(&mut w, &root),
        B::Doc(vec![])
    );
    assert_eq!(expression(&mut w, &string("$$var.x")).unwrap_err().0, 17276);
    assert_eq!(expression(&mut w, &string("$a..b")).unwrap_err().0, 16872);
}

#[test]
fn stages_observe_sort_projection_and_late_match() {
    let docs = [1, 3, 2, 0].map(|n| vec![("n".into(), B::Int(n))]).to_vec();
    let pipeline = [
        one("$match", one("n", one("$gt", B::Int(0)))),
        one("$sort", one("n", B::Int(-1))),
        one("$skip", B::Long(1)),
        one("$limit", B::Double(1.0)),
        one("$project", one("alias", string("$n"))),
        one("$match", one("alias", B::Int(2))),
        one("$count", string("count")),
    ];
    assert_eq!(
        run(&pipeline, docs).unwrap(),
        vec![vec![("count".into(), B::Int(1))]]
    );
    assert!(run(&pipeline, vec![]).unwrap().is_empty());
}

#[test]
fn groups_keep_first_seen_order_and_distinguish_missing_from_null() {
    let mut spec = vec![("_id".into(), string("$key"))];
    for op in [
        "sum", "avg", "min", "max", "first", "last", "push", "addToSet",
    ] {
        spec.push((op.into(), one(&format!("${op}"), string("$n"))));
    }
    let mut docs = vec![vec![("key".into(), string("x"))], vec![]];
    for n in [B::Null, B::Int(2), B::Long(2), B::Int(5)] {
        docs.push(vec![("key".into(), string("x")), ("n".into(), n)]);
    }
    let out = run(&[one("$group", B::Doc(spec))], docs).unwrap();
    assert_eq!(out.len(), 2);
    let values: Vec<_> = out[0].iter().map(|(_, v)| v.clone()).collect();
    assert_eq!(
        values,
        vec![
            string("x"),
            B::Long(9),
            B::Double(3.0),
            B::Int(2),
            B::Int(5),
            B::Null,
            B::Int(5),
            B::Array(vec![B::Null, B::Int(2), B::Long(2), B::Int(5)]),
            B::Array(vec![B::Null, B::Int(2), B::Int(5)])
        ]
    );
    assert_eq!(bson::get(&out[1], "_id"), &B::Null);
    assert_eq!(bson::get(&out[1], "avg"), &B::Null);
    assert_eq!(bson::get(&out[1], "sum"), &B::Int(0));
}

#[test]
fn malformed_pipelines_are_rejected_before_the_scan() {
    for (stage, code) in [
        (B::Null, 40323),
        (one("$match", B::Null), 15959),
        (one("$sort", B::Null), 15976),
        (one("$limit", B::Int(0)), 15958),
        (one("$skip", B::Int(-1)), 15956),
        (one("$project", B::Doc(vec![])), 40177),
        (one("$count", string("a.b")), 40156),
        (one("$group", B::Null), 15955),
        (one("$other", B::Null), 304),
    ] {
        assert_eq!(run(&[stage], vec![]).unwrap_err().0, code);
    }
    assert_eq!(run(&vec![B::Null; 501], vec![]).unwrap_err().0, 2);
}

#[test]
fn projection_and_work_limits_are_checked_before_returning_results() {
    let shape = B::Doc(vec![
        ("x".into(), string("$$ROOT")),
        ("y".into(), string("$$ROOT")),
    ]);
    let docs = vec![vec![("data".into(), B::Binary(0, vec![0; 600_000]))]];
    assert_eq!(run(&[one("$project", shape)], docs).unwrap_err().0, 17419);
    let mut w = Work::default();
    w.spend((64 << 20) + 1);
    assert!(parse(&mut w, &[one("$group", one("_id", B::Null))]).is_err());
}

#[test]
fn absent_fields_do_not_consume_the_projection_byte_budget() {
    let mut fields = vec![("_id".into(), B::Int(0)), ("big".into(), string("$source"))];
    fields.extend((0..100).map(|i| (format!("alias{i}"), string("$missing"))));
    let value = B::String("a".repeat(1_048_520));
    let docs = run(
        &[one("$project", B::Doc(fields))],
        vec![vec![("source".into(), value.clone())]],
    )
    .unwrap();
    assert_eq!(docs, vec![vec![("big".into(), value)]]);
}
