use super::*;
use crate::{raw::json_object, store::testing::db};
use time::Duration;

fn row(kind: &str, seq: i64, engine: &str) -> Row {
    Row {
        service: "rds".into(),
        region: "east".into(),
        kind: kind.into(),
        seq,
        name: format!("item{seq}"),
        document: Fields::from([("Engine".into(), Raw::String(engine.into()))]),
        ..Row::default()
    }
}

#[test]
fn copy_and_restore_validation_order() {
    let mut copy=json_object(br#"{"SourceDBClusterSnapshotIdentifier":"DB","TargetDBClusterSnapshotIdentifier":"Copy-2"}"#).unwrap();
    check(COPY, &mut copy).unwrap();
    assert_eq!(text(&copy, SOURCE), "db");
    assert_eq!(text(&copy, TARGET), "copy-2");
    copy.insert(TARGET.into(), Raw::String("bad--name".into()));
    assert!(check(COPY, &mut copy).is_err());
    copy.insert("KmsKeyId".into(), Raw::String("alias/aws/rds".into()));
    let err = check(COPY, &mut copy).unwrap_err();
    assert_eq!(err.code.as_deref(), Some("InvalidParameterValue"));
    assert!(err.fault.message.starts_with("KmsKeyId:"));
    assert!(
        check(POINT, &mut copy)
            .unwrap_err()
            .fault
            .message
            .contains("UseLatestRestorableTime")
    );
    assert!(
        check(RESTORE, &mut copy)
            .unwrap_err()
            .fault
            .message
            .contains("encryption settings")
    );
}

#[test]
fn sql_snapshot_keeps_exact_data_after_cluster_removal_and_detects_changes() {
    let db = db();
    let tx = db.unchecked_transaction().unwrap();
    tx.execute_batch(
        "INSERT INTO aws_aurora_sql_tables VALUES(1,'t','[]',2);
        INSERT INTO aws_aurora_sql_rows VALUES(1,'t',1,'猫');",
    )
    .unwrap();
    let mut cluster = row("dbCluster", 1, "aurora-mysql");
    cluster.tags.insert("source".into(), "v".into());
    cluster
        .document
        .insert("CopyTagsToSnapshot".into(), Raw::Bool(true));
    let now = OffsetDateTime::UNIX_EPOCH;
    clusters::aurora_mark(&mut cluster.document, "creating", now);
    let mut snapshot = row(KIND, 2, "aurora-mysql");
    assert!(fill(&tx, &cluster, &mut snapshot, now).is_err());
    assert!(fill(&tx, &cluster, &mut snapshot, now + Duration::seconds(3)).unwrap());
    assert_eq!(snapshot.tags, cluster.tags);
    let Raw::Object(held) = &snapshot.document[SQL] else {
        panic!()
    };
    assert_eq!(data::bytes(held), 3);
    assert_eq!(
        text(held, "SHA256"),
        "7b5e600a2e2af384ead6c0acc4c73b627ba58f095a86070b78bba7ea1e03a532"
    );
    stored(&tx, &snapshot, Some(&cluster)).unwrap();
    drop_data(&tx, cluster.seq).unwrap();
    data::verify(&tx, &snapshot).unwrap();
    let restored = row("dbCluster", 3, "aurora-mysql");
    stored(&tx, &restored, Some(&snapshot)).unwrap();
    tx.execute(
        "UPDATE aws_aurora_sql_rows SET data='犬' WHERE cluster_seq=2",
        [],
    )
    .unwrap();
    assert!(data::verify(&tx, &snapshot).is_err());
    drop_data(&tx, snapshot.seq).unwrap();
    assert_eq!(
        tx.query_row(
            "SELECT data FROM aws_aurora_sql_rows WHERE cluster_seq=3",
            [],
            |r| r.get::<_, String>(0)
        )
        .unwrap(),
        "猫"
    );
}

#[test]
fn documents_remap_index_and_collection_references_without_retry_state() {
    let db = db();
    let tx = db.unchecked_transaction().unwrap();
    tx.execute_batch(
        "INSERT INTO aws_docdb_collections VALUES(1,1,'db','collection');
        INSERT INTO aws_docdb_indexes VALUES(1,1,'index',x'01');
        INSERT INTO aws_docdb_documents VALUES(1,1,1,x'01',2,x'1234');
        INSERT INTO aws_docdb_keys VALUES(1,x'02',1);
        INSERT INTO aws_docdb_writes VALUES(1,x'01',1,0,x'01');",
    )
    .unwrap();
    let cluster = row("dbCluster", 1, "docdb");
    let mut snapshot = row(KIND, 2, "docdb");
    assert!(fill(&tx, &cluster, &mut snapshot, OffsetDateTime::UNIX_EPOCH).unwrap());
    assert_eq!(snapshot.document[DOCS], Raw::Bool(true));
    stored(&tx, &snapshot, Some(&cluster)).unwrap();
    tx.execute("DELETE FROM aws_docdb_collections WHERE owner=1", [])
        .unwrap();
    let restored = row("dbCluster", 3, "docdb");
    stored(&tx, &restored, Some(&snapshot)).unwrap();
    for owner in [-2, 3] {
        let count:i64=tx.query_row("SELECT count(*) FROM aws_docdb_keys k JOIN aws_docdb_indexes i ON k.idx=i.id
        JOIN aws_docdb_documents d ON d.id=k.document JOIN aws_docdb_collections c ON c.id=i.collection
        WHERE c.owner=?1 AND d.owner=c.owner AND d.collection=c.id AND d.document=x'1234'",[owner],|r|r.get(0)).unwrap();
        assert_eq!(count, 1);
    }
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_docdb_writes", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        1
    );
}

#[test]
fn neptune_is_configuration_only_and_explicit_tags_win() {
    let db = db();
    let tx = db.unchecked_transaction().unwrap();
    let mut source = row("dbCluster", 1, "neptune");
    source
        .document
        .insert("CopyTagsToSnapshot".into(), Raw::Bool(true));
    let mut snapshot = row(KIND, 2, "neptune");
    snapshot.tags.insert("own".into(), "yes".into());
    assert!(!fill(&tx, &source, &mut snapshot, OffsetDateTime::UNIX_EPOCH).unwrap());
    assert_eq!(snapshot.tags["own"], "yes");
    assert!(!snapshot.document.contains_key(SQL) && !snapshot.document.contains_key(DOCS));
    assert!(data::hold_room(&tx, 64 << 20).is_ok());
    assert!(data::hold_room(&tx, (64 << 20) + 1).is_err());
}
