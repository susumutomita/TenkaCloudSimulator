use super::*;

fn doc(k: &str, v: B) -> Doc {
    vec![(k.into(), v)]
}
fn arg(k: &str, v: B) -> B {
    B::Doc(doc(k, v))
}
fn test(query: &Doc, d: &Doc) -> bool {
    let w = &mut Work::default();
    let q = Query::new(w, query).unwrap();
    let result = q.matches(w, d);
    assert!(!w.exhausted());
    result
}

#[test]
fn paths_numeric_parts_and_missing_values() {
    let d = doc(
        "items",
        B::Array(vec![arg("n", B::Int(1)), arg("n", B::Int(3))]),
    );
    assert!(test(&doc("items.n", B::Long(3)), &d));
    assert!(test(&doc("items.0.n", B::Int(1)), &d));
    assert!(!test(&doc("items.00.n", B::Int(1)), &d));
    assert!(test(&doc("items", arg("$size", B::Double(2.0))), &d));
    assert!(test(&doc("missing", B::Null), &d));
    assert!(test(&doc("missing", arg("$exists", B::Int(0))), &d));
    assert!(!test(
        &doc("missing", arg("$type", B::String("null".into()))),
        &d
    ));
    assert!(!test(
        &doc("missing", arg("$nin", B::Array(vec![B::Null]))),
        &d
    ));
    let mut paths = ["1a", "10", "9", "01", "0", "-1"].map(|name| vec![name.to_string()]);
    paths.sort_by(|a, b| order(a, b));
    assert_eq!(
        paths.map(|p| p[0].clone()),
        ["0", "9", "10", "-1", "01", "1a"]
    );
}

#[test]
fn comparisons_and_element_scope() {
    let d = doc("n", B::Array(vec![B::Int(1), B::Int(4)]));
    let range = B::Doc(vec![("$lt".into(), B::Int(4)), ("$gt".into(), B::Long(1))]);
    assert!(test(&doc("n", range.clone()), &d));
    assert!(!test(&doc("n", arg("$elemMatch", range)), &d));
    assert!(test(
        &doc("n", arg("$all", B::Array(vec![B::Long(4), B::Double(1.0)]))),
        &d
    ));
    assert!(!test(&doc("n", arg("$all", B::Array(vec![]))), &d));
    assert!(test(&doc("n", arg("$gt", B::Min)), &d));
    assert!(!test(&doc("n", arg("$lt", B::Double(f64::NAN))), &d));
    let modulo = arg("$mod", B::Array(vec![B::Double(-1.1), B::Int(0)]));
    assert!(test(&doc("n", modulo), &doc("n", B::Long(i64::MIN))));
    assert!(test(&doc("$nor", B::Array(vec![arg("n", B::Int(3))])), &d));
}

#[test]
fn id_lookup_empty_in_and_regex() {
    let w = &mut Work::default();
    let ids = |w: &mut Work, v| Query::new(w, &doc("_id", v)).unwrap().ids;
    assert_eq!(ids(w, arg("$in", B::Array(vec![]))), Some(vec![]));
    assert_eq!(
        ids(w, arg("$eq", B::Int(3))),
        Some(vec![bson::key(&B::Int(3))])
    );
    let regex = B::Regex("^a".into(), "i".into());
    assert_eq!(ids(w, arg("$in", B::Array(vec![regex.clone()]))), None);
    assert_eq!(
        ids(w, arg("$eq", regex.clone())),
        Some(vec![bson::key(&regex)])
    );
    assert_eq!(ids(w, arg("$in", B::Array(vec![B::Null; 1001]))), None);
    assert!(test(
        &doc("_id", arg("$in", B::Array(vec![regex]))),
        &doc("_id", B::String("Alice".into()))
    ));
}

#[test]
fn regex_options_cost_and_refusals() {
    let d = doc("s", B::String("row\nA.42".into()));
    let re = B::Doc(vec![
        ("$options".into(), B::String("mi".into())),
        ("$regex".into(), B::String(r"^a\Q.\E\d+$".into())),
    ]);
    assert!(test(&doc("s", re), &d));
    assert!(!test(
        &doc("s", B::Regex(r"\w".into(), "".into())),
        &doc("s", B::String("東".into()))
    ));
    for (text, flags, code) in [
        ("a".repeat(1001), "", 2),
        ("x".to_string(), "g", 303),
        ("(abcdef){1000}".into(), "", 2),
        ("(?=a)".into(), "", 2),
        (r"(.)\1".into(), "", 2),
    ] {
        let e = Condition::new(&mut Work::default(), &B::Regex(text, flags.into()))
            .err()
            .unwrap();
        assert_eq!(e.0, code);
    }
    let w = &mut Work::default();
    assert!(w.spend((64 << 20) - (1 << 17) - 9));
    let cond = Condition::new(w, &B::Regex("a".into(), "".into())).unwrap();
    assert!(cond.single(w, &B::String("a".into())));
    assert!(!cond.single(w, &B::String("a".into())));
    assert!(w.exhausted());
}

#[test]
fn tuple_correlation_and_parallel_arrays() {
    let w = &mut Work::default();
    let d = doc(
        "a",
        B::Array(vec![arg("x", B::Int(2)), arg("y", B::Int(9))]),
    );
    let paths = vec![vec!["a".into(), "x".into()], vec!["a".into(), "y".into()]];
    let values = tuples(w, &d, &paths).unwrap();
    assert_eq!(
        values,
        vec![vec![&B::Int(2), &B::None], vec![&B::None, &B::Int(9)]]
    );
    let empty = doc("a", B::Array(vec![]));
    assert_eq!(
        tuples(w, &empty, &[vec!["a".into()]]).unwrap(),
        vec![vec![&B::Empty]]
    );
    let d = vec![
        ("a".into(), B::Array(vec![])),
        ("b".into(), B::Array(vec![])),
    ];
    let err = tuples(w, &d, &[vec!["a".into()], vec!["b".into()]]).unwrap_err();
    assert_eq!(err.0, 171);
    assert_eq!(err.1, "cannot index parallel arrays [b] [a]");
}

#[test]
fn array_sort_selects_first_and_preserves_equal_order() {
    let w = &mut Work::default();
    let sort = Sort::new(&doc("a", B::Int(-1))).unwrap().unwrap();
    let d = doc("a", B::Array(vec![B::Int(2), B::Int(7)]));
    assert_eq!(sort.key(w, &d).unwrap(), vec![B::Int(7)]);
    assert_eq!(sort.key(w, &Vec::new()).unwrap(), vec![B::Null]);
    for n in [0, 1, 19, 20, 21, 39, 40, 41, 61, 117, 999] {
        let mut expected: Vec<i32> = (0..n).collect();
        let items = expected.iter().map(|&i| (vec![B::Int(i % 7)], i)).collect();
        expected.sort_by_key(|i| -(i % 7));
        assert_eq!(sort.in_order(w, items).unwrap(), expected);
    }
}

#[test]
fn projection_preserves_field_order_and_computes_missing_paths() {
    let w = &mut Work::default();
    let d = vec![
        ("_id".into(), B::Int(3)),
        ("a".into(), B::Array(vec![B::Int(7), arg("x", B::Int(2))])),
    ];
    let spec = vec![
        ("a.x".into(), B::Bool(true)),
        ("n.k".into(), B::String("$_id".into())),
        ("_id".into(), B::Int(0)),
    ];
    let shape = Shape::new(w, &spec, true).unwrap().unwrap();
    assert_eq!(
        shape.apply(w, &d),
        vec![
            ("a".into(), B::Array(vec![arg("x", B::Int(2))])),
            ("n".into(), arg("k", B::Int(3)))
        ]
    );
    assert_eq!(Shape::new(w, &spec, false).err().unwrap().0, 305);
    for (a, b, value, code) in [
        ("a", "b", 0, 31254),
        ("a", "a.b", 1, 31249),
        ("b.a", "b", 1, 31249),
    ] {
        assert_eq!(
            Shape::new(
                w,
                &vec![(a.into(), B::Int(1)), (b.into(), B::Int(value))],
                false
            )
            .err()
            .unwrap()
            .0,
            code
        );
    }
}

#[test]
fn upsert_equality_seed_preserves_order_and_detects_conflicts() {
    let w = &mut Work::default();
    let filter = doc(
        "$and",
        B::Array(vec![
            arg("a.x", arg("$eq", B::Int(1))),
            arg("_id", arg("$in", B::Array(vec![B::Int(2)]))),
        ]),
    );
    let mut out = vec![];
    seed(w, &mut out, &filter, false).unwrap();
    assert_eq!(
        out,
        vec![("a".into(), arg("x", B::Int(1))), ("_id".into(), B::Int(2))]
    );
    assert_eq!(seed(w, &mut out, &filter, false).unwrap_err().0, 54);
    let mut replaced = vec![];
    seed(w, &mut replaced, &filter, true).unwrap();
    assert_eq!(replaced, doc("_id", B::Int(2)));
}

#[test]
fn long_non_equality_filters_do_not_create_a_deep_upsert_seed() {
    let path = format!("{}x", "a.".repeat(200));
    for value in [
        B::Regex("x".into(), String::new()),
        B::Doc(vec![("$gt".into(), B::Int(1))]),
    ] {
        let mut out = vec![];
        seed(
            &mut Work::default(),
            &mut out,
            &vec![(path.clone(), value)],
            false,
        )
        .unwrap();
        assert!(out.is_empty());
    }
    let mut out = vec![];
    assert_eq!(
        seed(
            &mut Work::default(),
            &mut out,
            &vec![(path, B::Int(1))],
            false
        )
        .unwrap_err()
        .0,
        15
    );
}
#[test]
fn bracket_literals_and_posix_classes_follow_re2() {
    for (pattern, text) in [
        ("[a&&b]", "&"),
        ("[a&&b]", "a"),
        ("[[]", "["),
        ("[[:alpha:]&&]", "A"),
        ("[~~a]", "~"),
        ("[]a]", "]"),
    ] {
        let w = &mut Work::default();
        assert!(
            pattern::Pattern::new(w, pattern, "")
                .unwrap()
                .matches(w, &B::String(text.into())),
            "{pattern}"
        );
    }
}
