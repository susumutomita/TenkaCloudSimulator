use super::*;
use rusqlite::Connection;

fn run(tx: &mut Tx<'_>, cmd: &str, arg: B, extras: Doc) -> Result<Doc> {
    let mut d = vec![(cmd.into(), arg)];
    d.extend(extras);
    let mut f = Fields::new(cmd, &d);
    let result = tx.ddl(cmd, &mut f)?;
    f.done()?;
    Ok(result)
}

fn name(s: &str) -> B {
    B::String(s.into())
}
fn key(k: &str, sign: B) -> B {
    B::Doc(vec![(k.into(), sign)])
}
fn index(n: &str, k: &str, opts: Doc) -> B {
    let mut d = vec![("key".into(), key(k, B::Int(1))), ("name".into(), name(n))];
    d.extend(opts);
    B::Doc(d)
}
fn create_indexes(tx: &mut Tx<'_>, items: Vec<B>) -> Result<Doc> {
    run(
        tx,
        "createIndexes",
        name("items"),
        vec![("indexes".into(), B::Array(items))],
    )
}
fn drop_indexes(tx: &mut Tx<'_>, value: B) -> Result<Doc> {
    run(
        tx,
        "dropIndexes",
        name("items"),
        vec![("index".into(), value)],
    )
}
fn sample(tx: &mut Tx<'_>, id: i32, n: i32) -> i64 {
    let c = tx.collection("items", true).unwrap().unwrap();
    let data = bson::encode(&vec![("_id".into(), B::Int(id)), ("n".into(), B::Int(n))]).unwrap();
    let size = data.len() as i64;
    tx.conn
        .execute(
            "INSERT INTO aws_docdb_documents(owner,collection,key,size,document) VALUES(?,?,?,?,?)",
            (tx.owner, c.id, bson::key(&B::Int(id)), size, data),
        )
        .unwrap();
    size
}

#[test]
fn command_fields_namespace_and_database_scope() {
    let conn = Connection::open_in_memory().unwrap();
    let mut tx = Tx::test(&conn, 1, "practice");
    assert_eq!(run(&mut tx, "ping", B::Int(1), vec![]).unwrap(), vec![]);
    assert_eq!(
        run(&mut tx, "endSessions", B::Int(1), vec![])
            .unwrap_err()
            .0,
        14
    );
    assert_eq!(
        run(&mut tx, "listDatabases", B::Int(1), vec![])
            .unwrap_err()
            .0,
        13
    );
    run(&mut tx, "create", name("items"), vec![]).unwrap();
    assert_eq!(
        run(&mut tx, "create", name("items"), vec![]).unwrap_err().0,
        48
    );
    conn.execute(
        "INSERT INTO aws_docdb_collections(owner,db,name) VALUES(2,'other','items')",
        [],
    )
    .unwrap();
    tx.db = "admin".into();
    let out = run(
        &mut tx,
        "listDatabases",
        B::Int(1),
        vec![
            ("filter".into(), key("empty", B::Bool(true))),
            ("nameOnly".into(), B::Bool(true)),
        ],
    )
    .unwrap();
    assert_eq!(
        out,
        vec![(
            "databases".into(),
            B::Array(vec![key("name", name("practice"))])
        )]
    );
    tx.db = "practice".into();
    let out = run(&mut tx, "drop", name("items"), vec![]).unwrap();
    assert_eq!(
        out,
        vec![
            ("nIndexesWas".into(), B::Int(1)),
            ("ns".into(), name("practice.items"))
        ]
    );
    assert_eq!(
        run(&mut tx, "drop", name("items"), vec![]).unwrap_err().0,
        26
    );
}

#[test]
fn options_are_checked_before_listing_or_mutating() {
    let conn = Connection::open_in_memory().unwrap();
    let mut tx = Tx::test(&conn, 1, "practice");
    let cursor = vec![("cursor".into(), key("batchSize", B::Int(-1)))];
    assert_eq!(
        run(&mut tx, "listIndexes", name("items"), cursor.clone())
            .unwrap_err()
            .0,
        2
    );
    assert_eq!(
        run(&mut tx, "listCollections", B::Int(1), cursor)
            .unwrap_err()
            .0,
        2
    );
    assert_eq!(
        run(&mut tx, "createIndexes", name("items"), vec![])
            .unwrap_err()
            .0,
        40414
    );
    assert_eq!(create_indexes(&mut tx, vec![]).unwrap_err().0, 2);
    assert!(tx.collection("items", false).unwrap().is_none());
}

#[test]
fn canonical_index_definition_name_and_key_conflicts() {
    let conn = Connection::open_in_memory().unwrap();
    let mut tx = Tx::test(&conn, 1, "practice");
    let item = index(
        "by_n",
        "n",
        vec![
            ("v".into(), B::Int(1)),
            ("background".into(), B::Bool(true)),
        ],
    );
    let out = create_indexes(&mut tx, vec![item.clone(), item]).unwrap();
    assert_eq!(
        out,
        vec![
            ("numIndexesBefore".into(), B::Int(1)),
            ("numIndexesAfter".into(), B::Int(2)),
            ("createdCollectionAutomatically".into(), B::Bool(true))
        ]
    );
    let c = tx.collection("items", false).unwrap().unwrap();
    assert_eq!(
        c.indexes[0].spec,
        vec![
            ("v".into(), B::Int(3)),
            ("key".into(), key("n", B::Int(1))),
            ("name".into(), name("by_n"))
        ]
    );
    for (spec, code) in [
        (index("other", "n", vec![]), 85),
        (index("by_n", "different", vec![]), 86),
        (
            index("a", "_id", vec![("sparse".into(), B::Bool(false))]),
            197,
        ),
        (index("_id_", "a", vec![]), 2),
        (index("a", "x..y", vec![]), 67),
        (index("a", "x", vec![("unknown".into(), B::Int(1))]), 303),
    ] {
        assert_eq!(create_indexes(&mut tx, vec![spec]).unwrap_err().0, code);
    }
    assert_eq!(
        drop_indexes(&mut tx, key("_id", B::Long(1))).unwrap_err().0,
        72
    );
    assert_eq!(
        drop_indexes(&mut tx, B::Array(vec![key("n", B::Int(1))]))
            .unwrap_err()
            .0,
        14
    );
    assert_eq!(drop_indexes(&mut tx, name("other")).unwrap_err().0, 27);
    drop_indexes(&mut tx, B::Array(vec![name("*"), name("_id_")])).unwrap();
    assert!(
        tx.collection("items", false)
            .unwrap()
            .unwrap()
            .indexes
            .is_empty()
    );
}

#[test]
fn unique_index_charges_existing_values_and_releases_bytes() {
    let conn = Connection::open_in_memory().unwrap();
    let mut tx = Tx::test(&conn, 1, "practice");
    let base = sample(&mut tx, 1, 5);
    let state = || {
        conn.query_row(
            "SELECT size,(SELECT count(*) FROM aws_docdb_keys) FROM aws_docdb_documents",
            [],
            |r| Ok((r.get::<_, i64>(0)?, r.get::<_, i64>(1)?)),
        )
        .unwrap()
    };
    create_indexes(
        &mut tx,
        vec![index("by_n", "n", vec![("unique".into(), B::Bool(true))])],
    )
    .unwrap();
    assert_eq!(state(), (base + 64 + bson::key(&B::Int(5)).len() as i64, 1));
    drop_indexes(&mut tx, key("n", B::Double(1.0))).unwrap();
    assert_eq!(state(), (base, 0));
}

#[test]
fn duplicate_unique_build_rolls_back_in_callers_transaction() {
    let conn = Connection::open_in_memory().unwrap();
    let mut tx = Tx::test(&conn, 1, "practice");
    let size = sample(&mut tx, 1, 5) + sample(&mut tx, 2, 5);
    conn.execute_batch("SAVEPOINT ddl").unwrap();
    let failure = create_indexes(
        &mut tx,
        vec![index("by_n", "n", vec![("unique".into(), B::Bool(true))])],
    )
    .unwrap_err();
    assert_eq!(failure.0, 11000);
    conn.execute_batch("ROLLBACK TO ddl; RELEASE ddl").unwrap();
    let stored: i64 = conn
        .query_row("SELECT sum(size) FROM aws_docdb_documents", [], |r| {
            r.get(0)
        })
        .unwrap();
    assert_eq!(stored, size);
    let keys: i64 = conn
        .query_row("SELECT count(*) FROM aws_docdb_keys", [], |r| r.get(0))
        .unwrap();
    assert_eq!(keys, 0);
    assert!(
        tx.collection("items", false)
            .unwrap()
            .unwrap()
            .indexes
            .is_empty()
    );
}

#[test]
fn list_filters_before_projection_and_includes_implicit_id_index() {
    let conn = Connection::open_in_memory().unwrap();
    let mut tx = Tx::test(&conn, 1, "practice");
    run(&mut tx, "create", name("items"), vec![]).unwrap();
    let collections = run(
        &mut tx,
        "listCollections",
        B::Int(1),
        vec![
            ("filter".into(), key("info.readOnly", B::Bool(false))),
            ("nameOnly".into(), B::Bool(true)),
        ],
    )
    .unwrap();
    let indexes = run(&mut tx, "listIndexes", name("items"), vec![]).unwrap();
    for (reply, ns, item) in [
        (
            collections,
            "practice.$cmd.listCollections",
            vec![
                ("name".into(), name("items")),
                ("type".into(), name("collection")),
            ],
        ),
        (indexes, "practice.items", id_index()),
    ] {
        let expected = vec![(
            "cursor".into(),
            B::Doc(vec![
                ("firstBatch".into(), B::Array(vec![B::Doc(item)])),
                ("id".into(), B::Long(0)),
                ("ns".into(), name(ns)),
            ]),
        )];
        assert_eq!(
            bson::encode(&reply).unwrap(),
            bson::encode(&expected).unwrap()
        );
    }
    run(&mut tx, "dropDatabase", B::Int(1), vec![]).unwrap();
    assert!(tx.collection("items", false).unwrap().is_none());
}
