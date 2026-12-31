use super::super::testing::db;
use super::*;

fn resource(id: &str, seq: i64) -> Row {
    Row {
        service: "rds".into(),
        region: "us-east-1".into(),
        kind: "dbInstance".into(),
        parent: "cluster".into(),
        id: id.into(),
        name: "name".into(),
        arn: format!("arn:local:{id}"),
        seq,
        generation: 1,
        ..Row::default()
    }
}

#[test]
fn encoding_budgets_are_go_json_bytes() {
    let mut row = resource("one", 1);
    row.document
        .insert("tag".into(), Raw::String("<界>".into()));
    row.document.insert("n".into(), Raw::Number("1.500".into()));
    row.tags.insert("B".into(), "&".into());
    row.tags.insert("A".into(), "🌟".into());
    let (doc, tags) = encode_row(&row).unwrap();
    assert_eq!(doc, r#"{"n":1.500,"tag":"\u003c界\u003e"}"#);
    assert_eq!(tags, r#"{"A":"🌟","B":"\u0026"}"#);
    for extra in [0, 1] {
        row.document.insert(
            "pad".into(),
            Raw::String("a".repeat(MAX_DOCUMENT_BYTES - doc.len() - r#","pad":"""#.len() + extra)),
        );
        if extra == 0 {
            assert_eq!(encode_row(&row).unwrap().0.len(), MAX_DOCUMENT_BYTES);
        } else {
            assert!(
                matches!(encode_row(&row), Err(Error::Fault(f)) if f.kind == "limit" && f.message == "The resource description exceeds the simulator's 64 KiB metadata limit.")
            );
        }
    }
}

#[test]
fn stored_budget_counts_characters_but_prefix_list_counts_bytes() -> Result<()> {
    let mut conn = db();
    let tx = conn.transaction()?;
    let mut row = resource("one", next_seq(&tx)?);
    row.document.insert("v".into(), Raw::String("界".into()));
    row.tags.insert("é".into(), "🌟".into());
    insert_row(&tx, &row)?;
    tx.execute("INSERT INTO aws_ec2_prefix_list_entries(region,list,cidr,description,since,until) VALUES('r','l','c','界',1,2)",[])?;
    assert_eq!(stored_bytes(&tx)?, 9 + 9 + 3 + 200);
    Ok(())
}

#[test]
fn aggregate_limit_rollback_includes_sequence_and_replacement() -> Result<()> {
    let mut conn = db();
    // Generate the exact external contribution without storing a 32 MiB fixture.
    conn.execute_batch("CREATE TEMP VIEW aws_ec2_prefix_list_entries AS SELECT zeroblob(33554432-200-4) AS description")?;
    let row = resource("one", 1);
    {
        let tx = conn.transaction()?;
        assert_eq!(next_seq(&tx)?, 1);
        insert_row(&tx, &row)?;
        assert_eq!(stored_bytes(&tx)?, MAX_STORED_BYTES);
        tx.commit()?;
    }
    {
        let tx = conn.transaction()?;
        let mut changed = row.clone();
        changed.tags.insert("new".into(), "v".into());
        assert!(
            matches!(update_row(&tx,&changed), Err(Error::Fault(f)) if f.kind == "limit" && f.message == "The simulator catalog metadata budget is exhausted.")
        );
    }
    {
        let tx = conn.transaction()?;
        let other = resource("two", next_seq(&tx)?);
        insert_unchecked(&tx, &other)?;
        assert!(matches!(within_budget(&tx), Err(Error::Fault(f)) if f.kind == "limit"));
    }
    let tx = conn.transaction()?;
    assert_eq!(next_seq(&tx)?, 2);
    assert_eq!(stored_bytes(&tx)?, MAX_STORED_BYTES);
    delete_row(&tx, &row)?;
    Ok(())
}

#[test]
fn conditional_writes_reject_changed_or_replaced_resources() -> Result<()> {
    let mut conn = db();
    let tx = conn.transaction()?;
    let mut row = resource("one", next_seq(&tx)?);
    row.generation = 88;
    insert_row(&tx, &row)?;
    row.generation = 1;
    let mut conflict = resource("other", 2);
    conflict.arn.clone_from(&row.arn);
    assert!(matches!(insert_row(&tx,&conflict), Err(Error::Fault(f)) if f.kind == "conflict"));
    row.name = "must not rename".into();
    row.document.insert("Value".into(), Raw::Bool(true));
    row.tags.insert("A".into(), "new".into());
    update_row(&tx, &row)?;
    assert!(matches!(delete_row(&tx, &row), Err(Error::Stale)));
    assert!(matches!(update_row(&tx, &row), Err(Error::Stale)));
    let saved: (String, String, String, i64) = tx.query_row(
        "SELECT name, document, tags, generation FROM aws_catalog_resources",
        [],
        |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?)),
    )?;
    assert_eq!(
        saved,
        (
            "name".into(),
            r#"{"Value":true}"#.into(),
            r#"{"A":"new"}"#.into(),
            2
        )
    );
    let original = resource("one", 1);
    row.generation = 2;
    delete_row(&tx, &row)?;
    let replacement = resource("one", next_seq(&tx)?);
    insert_row(&tx, &replacement)?;
    assert!(matches!(delete_row(&tx, &original), Err(Error::Stale)));
    assert!(matches!(update_row(&tx, &original), Err(Error::Stale)));
    Ok(())
}

#[test]
fn guard_runs_before_deletion_and_children_are_scoped() -> Result<()> {
    let mut conn = db();
    let tx = conn.transaction()?;
    let mut row = resource("one", next_seq(&tx)?);
    row.document
        .insert("DeletionProtection".into(), Raw::Bool(true));
    insert_row(&tx, &row)?;
    for (kind, label) in [("dbInstance", "DB Instance"), ("dbCluster", "Cluster")] {
        row.kind = kind.into();
        assert!(
            matches!(delete_row(&tx,&row), Err(Error::Modeled(f,"InvalidParameterCombination")) if f.kind == "missing" && f.message==format!("Cannot delete protected {label}, please disable deletion protection and try again."))
        );
    }
    row.service = "another".into();
    rds_unprotected(&row)?;
    let mut other = resource("two", next_seq(&tx)?);
    other.region = "us-east-2".into();
    insert_row(&tx, &other)?;
    let kinds = ["dbInstance", "dbCluster"];
    assert_eq!(
        count_children(&tx, "rds", "us-east-1", "cluster", &kinds)?,
        1
    );
    delete_children(&tx, "rds", "us-east-1", "not-cluster", &kinds)?;
    assert_eq!(
        count_children(&tx, "rds", "us-east-1", "cluster", &kinds)?,
        1
    );
    delete_children(&tx, "rds", "us-east-2", "cluster", &kinds)?;
    assert_eq!(
        count_children(&tx, "rds", "us-east-2", "cluster", &kinds)?,
        0
    );
    assert_eq!(
        count_children(&tx, "rds", "us-east-1", "cluster", &kinds)?,
        1
    );
    Ok(())
}

#[test]
fn ignored_sequence_update_is_not_a_resource_conflict() -> Result<()> {
    let mut conn = db();
    let tx = conn.transaction()?;
    tx.execute_batch(
        "CREATE TEMP TRIGGER hold_next BEFORE UPDATE ON aws_catalog_sequence
         BEGIN SELECT RAISE(IGNORE); END;",
    )?;
    assert!(matches!(
        next_seq(&tx),
        Err(Error::Invalid(
            "catalog sequence did not advance exactly once"
        ))
    ));
    assert!(matches!(exactly_one(Ok(0)), Err(Error::Stale)));
    assert!(matches!(exactly_one(Ok(2)), Err(Error::Stale)));
    assert!(matches!(
        exactly_one(Err(rusqlite::Error::QueryReturnedNoRows)),
        Err(Error::Database(rusqlite::Error::QueryReturnedNoRows))
    ));
    Ok(())
}
