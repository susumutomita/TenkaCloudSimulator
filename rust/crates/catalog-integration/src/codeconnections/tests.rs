use super::*;
fn db() -> Connection {
    let db = Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    db.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])
        .unwrap();
    db
}

fn pending(id: &str, name: &str, provider: &str) -> Row {
    let mut row = Row {
        service: "codeconnections".into(),
        kind: "connection".into(),
        id: id.into(),
        name: name.into(),
        region: "us-east-1".into(),
        arn: format!("arn:aws:codeconnections:us-east-1:000000000000:connection/{id}"),
        generation: 1,
        ..Row::default()
    };
    row.document
        .insert("ConnectionStatus".into(), Raw::String("PENDING".into()));
    if !provider.is_empty() {
        row.document
            .insert("ProviderType".into(), Raw::String(provider.into()));
    }
    row.tags.insert("team".into(), "green".into());
    row
}

fn insert(db: &Connection, rows: &mut [Row]) {
    let tx = db.unchecked_transaction().unwrap();
    for row in rows {
        row.seq = write::next_seq(&tx).unwrap();
        write::insert_row(&tx, row).unwrap();
    }
    tx.commit().unwrap();
}

#[test]
fn new_connection_needs_exact_name_and_provider() {
    let allowed = Connections(BTreeSet::from(["tides".into()]));
    for (name, provider) in [
        ("Tides", "GitHub"),
        ("tides", "GitHubEnterpriseServer"),
        ("tides", "github"),
        ("tides", ""),
    ] {
        let mut row = pending("one", name, provider);
        let original = row.clone();
        allowed.record(&mut row);
        assert_eq!(row, original);
    }
    let mut row = pending("two", "tides", "GitHub");
    allowed.record(&mut row);
    assert_eq!(
        row.document["ConnectionStatus"],
        Raw::String("AVAILABLE".into())
    );
}

#[test]
fn startup_updates_pending_across_regions_once() {
    let db = db();
    let allowed = Connections(BTreeSet::from(["tides".into()]));
    let mut rows = [
        pending("one", "tides", "GitHub"),
        pending("two", "tides", "GitHub"),
        pending("three", "rocks", "GitHub"),
        pending("four", "tides", "Bitbucket"),
        pending("five", "tides", "GitHub"),
        pending("six", "tides", "GitHub"),
    ];
    rows[1].region = "eu-west-1".into();
    rows[1].arn = "arn:aws:codestar-connections:eu-west-1:000000000000:connection/two".into();
    rows[4]
        .document
        .insert("ConnectionStatus".into(), Raw::String("ERROR".into()));
    rows[5].kind = "host".into();
    insert(&db, &mut rows);
    allowed.complete(&db).unwrap();
    allowed.complete(&db).unwrap();
    for (i, mut expected) in rows.into_iter().enumerate() {
        if i < 2 {
            expected
                .document
                .insert("ConnectionStatus".into(), Raw::String("AVAILABLE".into()));
            expected.generation += 1;
        }
        assert_eq!(
            read::find_arn(&db, &expected.service, &expected.arn).unwrap(),
            expected
        );
    }
}

#[test]
fn no_configuration_skips_loading_and_bad_data_prevents_updates() {
    let db = db();
    let mut rows = [
        pending("one", "tides", "GitHub"),
        pending("two", "tides", "GitHub"),
    ];
    insert(&db, &mut rows);
    db.execute(
        "UPDATE aws_catalog_resources SET document='invalid' WHERE id='two'",
        [],
    )
    .unwrap();
    Connections::default().complete(&db).unwrap();
    assert!(
        Connections(BTreeSet::from(["tides".into()]))
            .complete(&db)
            .is_err()
    );
    assert_eq!(
        read::find_arn(&db, &rows[0].service, &rows[0].arn).unwrap(),
        rows[0]
    );
}

#[test]
fn startup_retries_until_the_update_fits() {
    let db = db();
    let mut rows = [pending("one", "tides", "GitHub")];
    insert(&db, &mut rows);
    let row = &rows[0];
    let saved = || read::find_arn(&db, &row.service, &row.arn).unwrap();
    let allowed = Connections(BTreeSet::from(["tides".into()]));
    // Fill the catalog's logical metadata budget in memory, never the host disk.
    let remaining = write::MAX_STORED_BYTES - write::stored_bytes(&db).unwrap();
    db.execute(
        "INSERT INTO aws_catalog_resources
        (service,region,kind,parent,id,name,arn,document,tags,seq,generation)
        VALUES ('filler','','','','x','x','x',printf('%.*c',?,'x'),'',0,1)",
        [remaining],
    )
    .unwrap();
    assert_eq!(write::stored_bytes(&db).unwrap(), write::MAX_STORED_BYTES);
    for _ in 0..2 {
        assert!(
            matches!(allowed.complete(&db), Err(tenka_sim_aws_catalog::store::Error::Fault(f)) if f.kind == "limit")
        );
        assert_eq!(saved(), *row);
    }
    Connections::default().complete(&db).unwrap();
    assert_eq!(saved(), *row);
    db.execute(
        "DELETE FROM aws_catalog_resources WHERE service='filler'",
        [],
    )
    .unwrap();
    allowed.complete(&db).unwrap();
    allowed.complete(&db).unwrap();
    let mut expected = row.clone();
    expected.generation += 1;
    expected
        .document
        .insert("ConnectionStatus".into(), Raw::String("AVAILABLE".into()));
    assert_eq!(saved(), expected);
}
