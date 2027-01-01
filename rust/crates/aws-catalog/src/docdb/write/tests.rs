use super::*;
use rusqlite::Connection;

fn field(k: &str, v: B) -> B {
    B::Doc(vec![(k.into(), v)])
}
fn command(tx: &mut Tx<'_>, op: &str, mut args: Doc) -> Result<Doc> {
    args.insert(0, (op.into(), B::String("items".into())));
    tx.write(op, &mut Fields::new(op, &args))
}
fn document(id: i32, n: B) -> B {
    B::Doc(vec![("n".into(), n), ("_id".into(), B::Int(id))])
}
fn insert(tx: &mut Tx<'_>, docs: Vec<B>) -> Doc {
    command(tx, "insert", vec![("documents".into(), B::Array(docs))]).unwrap()
}
fn stored(tx: &mut Tx<'_>) -> Vec<Doc> {
    let c = tx.collection("items", false).unwrap();
    tx.matching(c.as_ref(), &Query::default(), None, 0)
        .unwrap()
        .into_iter()
        .map(|r| r.d)
        .collect()
}
fn errors(out: &Doc) -> Vec<&Doc> {
    let B::Array(items) = bson::get(out, "writeErrors") else {
        panic!("expected errors")
    };
    items
        .iter()
        .map(|v| match v {
            B::Doc(d) => d,
            _ => panic!("expected document"),
        })
        .collect()
}

#[test]
fn unordered_inserts_keep_error_indexes_and_duplicate_details_local() {
    let db = Connection::open_in_memory().unwrap();
    let mut tx = Tx::test(&db, 1, "demo");
    let item = document(7, B::Int(42));
    let out = command(
        &mut tx,
        "insert",
        vec![
            ("ordered".into(), B::Bool(false)),
            (
                "documents".into(),
                B::Array(vec![item.clone(), item, B::Null, document(9, B::Int(5))]),
            ),
        ],
    )
    .unwrap();
    assert_eq!(bson::get(&out, "n"), &B::Int(2));
    let failed = errors(&out);
    assert_eq!(failed.len(), 2);
    assert_eq!(bson::get(failed[0], "index"), &B::Int(1));
    assert_eq!(bson::get(failed[0], "code"), &B::Int(11000));
    assert_eq!(bson::get(failed[0], "keyPattern"), &field("_id", B::Int(1)));
    assert_eq!(bson::get(failed[0], "keyValue"), &field("_id", B::Int(7)));
    assert_eq!(bson::get(failed[1], "index"), &B::Int(2));
    assert_eq!(bson::get(failed[1], "code"), &B::Int(14));
    assert_eq!(bson::get(failed[1], "keyValue"), &B::None);
    let out = insert(
        &mut tx,
        vec![field("_id", B::Long(7)), document(8, B::Null)],
    );
    assert_eq!(bson::get(&out, "n"), &B::Int(0));
    assert_eq!(stored(&mut tx).len(), 2);
}

#[test]
fn multi_update_rolls_back_earlier_rows_on_failure_and_counts_noops() {
    let db = Connection::open_in_memory().unwrap();
    let mut tx = Tx::test(&db, 1, "demo");
    insert(&mut tx, vec![document(1, B::Int(1)), document(2, B::Null)]);
    let before = stored(&mut tx);
    let updates = B::Array(vec![
        B::Doc(vec![
            ("q".into(), B::Doc(vec![])),
            ("u".into(), field("$inc", field("n", B::Int(1)))),
            ("multi".into(), B::Bool(true)),
        ]),
        B::Doc(vec![
            ("q".into(), field("_id", B::Int(1))),
            ("u".into(), field("$set", field("n", B::Int(1)))),
        ]),
        B::Doc(vec![
            ("q".into(), field("_id", B::Int(2))),
            ("u".into(), field("$unset", field("_id", B::Int(1)))),
        ]),
    ]);
    let out = command(
        &mut tx,
        "update",
        vec![
            ("updates".into(), updates),
            ("ordered".into(), B::Bool(false)),
        ],
    )
    .unwrap();
    assert_eq!(bson::get(&out, "n"), &B::Int(1));
    assert_eq!(bson::get(&out, "nModified"), &B::Int(0));
    let failed = errors(&out);
    assert_eq!(bson::get(failed[0], "code"), &B::Int(14));
    assert_eq!(bson::get(failed[1], "code"), &B::Int(66));
    assert_eq!(stored(&mut tx), before);
}

#[test]
fn upsert_seeds_fields_and_projects_old_and_new_values() {
    let db = Connection::open_in_memory().unwrap();
    let mut tx = Tx::test(&db, 1, "demo");
    let clause = field("_id", B::Int(3));
    let inc = field("$inc", field("n", B::Int(1)));
    let upsert = B::Doc(vec![
        ("q".into(), clause.clone()),
        ("u".into(), inc.clone()),
        ("upsert".into(), B::Bool(true)),
    ]);
    let out = command(
        &mut tx,
        "update",
        vec![("updates".into(), B::Array(vec![upsert]))],
    )
    .unwrap();
    assert_eq!(
        bson::get(&out, "upserted"),
        &B::Array(vec![B::Doc(vec![
            ("index".into(), B::Int(0)),
            ("_id".into(), B::Int(3))
        ])])
    );
    for (op, new, n) in [("findandmodify", false, 1), ("findAndModify", true, 3)] {
        let out = command(
            &mut tx,
            op,
            vec![
                ("query".into(), clause.clone()),
                ("new".into(), B::Bool(new)),
                ("update".into(), inc.clone()),
                ("fields".into(), field("_id", B::Int(0))),
            ],
        )
        .unwrap();
        assert_eq!(bson::get(&out, "value"), &field("n", B::Int(n)));
        assert_eq!(
            bson::get(&out, "lastErrorObject"),
            &B::Doc(vec![
                ("n".into(), B::Int(1)),
                ("updatedExisting".into(), B::Bool(true))
            ])
        );
    }
    let out = command(
        &mut tx,
        "findAndModify",
        vec![
            ("query".into(), field("_id", B::Int(4))),
            ("upsert".into(), B::Bool(true)),
            ("update".into(), inc),
        ],
    )
    .unwrap();
    assert_eq!(bson::get(&out, "value"), &B::Null);
    let B::Doc(last) = bson::get(&out, "lastErrorObject") else {
        panic!()
    };
    assert_eq!(bson::get(last, "upserted"), &B::Int(4));
}

#[test]
fn sorting_precedes_skip_limit_and_single_removal() {
    let db = Connection::open_in_memory().unwrap();
    let mut tx = Tx::test(&db, 1, "demo");
    insert(
        &mut tx,
        vec![
            document(1, B::Int(3)),
            document(2, B::Int(8)),
            document(3, B::Int(5)),
        ],
    );
    let c = tx.collection("items", false).unwrap();
    let order = vec![("n".into(), B::Int(-1))];
    let sort = Sort::new(&order).unwrap().unwrap();
    let selected = tx
        .sorted(c.as_ref(), &Query::default(), &sort, 1, 1)
        .unwrap();
    assert_eq!(selected.len(), 1);
    assert_eq!(bson::get(&selected[0].d, "_id"), &B::Int(3));
    let out = command(
        &mut tx,
        "findAndModify",
        vec![
            ("sort".into(), B::Doc(order)),
            ("remove".into(), B::Bool(true)),
        ],
    )
    .unwrap();
    let B::Doc(value) = bson::get(&out, "value") else {
        panic!()
    };
    assert_eq!(bson::get(value, "_id"), &B::Int(2));
    assert_eq!(stored(&mut tx).len(), 2);
}

#[test]
fn retrying_guards_and_batch_limits() {
    let db = Connection::open_in_memory().unwrap();
    let mut tx = Tx::test(&db, 1, "demo");
    tx.retrying = true;
    let deletes = B::Array(vec![B::Doc(vec![
        ("q".into(), B::Doc(vec![])),
        ("limit".into(), B::Int(0)),
    ])]);
    let out = command(&mut tx, "delete", vec![("deletes".into(), deletes)]).unwrap();
    assert_eq!(bson::get(errors(&out)[0], "code"), &B::Int(301));
    let update = |u: B| {
        B::Doc(vec![
            ("q".into(), B::Doc(vec![])),
            ("u".into(), u),
            ("multi".into(), B::Bool(true)),
        ])
    };
    let out = command(
        &mut tx,
        "update",
        vec![
            ("ordered".into(), B::Bool(false)),
            (
                "updates".into(),
                B::Array(vec![
                    update(B::Doc(vec![])),
                    update(field("$set", B::Doc(vec![]))),
                ]),
            ),
        ],
    )
    .unwrap();
    let failed = errors(&out);
    assert_eq!(bson::get(failed[0], "code"), &B::Int(9));
    assert_eq!(bson::get(failed[1], "code"), &B::Int(301));
    for size in [0, 1001] {
        assert_eq!(
            command(
                &mut tx,
                "insert",
                vec![("documents".into(), B::Array(vec![B::Null; size]))]
            )
            .unwrap_err()
            .0,
            16
        );
    }
    assert_eq!(command(&mut tx, "delete", vec![]).unwrap_err().0, 40414);
}
