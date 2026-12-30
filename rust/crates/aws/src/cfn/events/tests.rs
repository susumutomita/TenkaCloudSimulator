use super::super::records;
use super::*;
use std::{
    sync::atomic::{AtomicU64, Ordering},
    time::Duration,
};
use tenka_sim_core::Task;

#[derive(Default)]
struct Fixture(AtomicU64);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1234
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(0);
        bytes[..8].copy_from_slice(&self.0.fetch_add(1, Ordering::Relaxed).to_be_bytes());
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        panic!()
    }
    fn spawn(&self, _: Task) {
        panic!()
    }
    fn log(&self, _: &str) {}
}

fn stack(id: &str) -> Record {
    Record {
        id: id.into(),
        name: "demo".into(),
        region: "west".into(),
        created: "1970-01-01T00:00:01Z".into(),
        ..Default::default()
    }
}

#[test]
fn native_document_and_legacy_template() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let mut record = stack("one");
    records::insert(&tx, &record).unwrap();
    let document: String = tx
        .query_row("SELECT document FROM aws_cfn_stacks", [], |r| r.get(0))
        .unwrap();
    assert_eq!(
        document,
        r#"{"ClientToken":"","RequestHash":"","Tags":{},"Name":"demo","ID":"one","Region":"west","Created":"1970-01-01T00:00:01Z","Outputs":{},"Resources":null,"Parameters":{}}"#
    );
    assert_eq!(
        records::template(&tx, "west", "demo", "", |_| Ok(()))
            .unwrap_err()
            .1,
        "The version that created this stack did not save its template."
    );
    assert_eq!(
        records::insert(&tx, &record).unwrap_err().0,
        "AlreadyExistsException"
    );
    record.name = "demo-b".into();
    record.id = "two".into();
    record.template = "original\r\n\t<&>".into();
    record.parameters.insert("hidden".into(), "secret".into());
    record.parameters.insert("ssm".into(), "/p".into());
    record
        .resolved_parameters
        .insert("ssm".into(), "actual".into());
    record.outputs.insert("Z".into(), "A".into());
    record.outputs.insert("A".into(), "Z".into());
    records::insert(&tx, &record).unwrap();
    let mut ids = Vec::new();
    let xml = records::describe(&tx, "west", "", |id| {
        ids.push(id.to_owned());
        Ok(())
    })
    .unwrap();
    assert_eq!(ids, ["*", "one", "two"]);
    assert!(xml.contains("<StackStatus>CREATE_COMPLETE</StackStatus>"));
    assert!(xml.find("<OutputKey>A").unwrap() < xml.find("<OutputKey>Z").unwrap());
    assert!(
        xml.contains("<ParameterValue>/p</ParameterValue><ResolvedValue>actual</ResolvedValue>")
    );
    assert!(!xml.contains("secret") && !xml.contains("original"));
    for stage in ["", "Original", "Processed"] {
        let xml = records::template(&tx, "west", "demo-b", stage, |id| {
            assert_eq!(id, "two");
            Ok(())
        })
        .unwrap();
        assert!(xml.contains("original&#xD;&#xA;&#x9;&lt;&amp;&gt;"));
    }
    assert!(records::template(&tx, "west", "two", "other", |_| panic!()).is_err());
}

#[test]
fn stable_cursor_and_generation_scoped_replay() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let host = Fixture::default();
    let mut record = stack("one");
    record.status = "DELETE_FAILED".into();
    records::insert(&tx, &record).unwrap();
    begin(&tx, &record).unwrap();
    save_token(&tx, &record, "request").unwrap();
    assert!(replay(&tx, "west", "demo", "request").unwrap().is_none());
    tx.execute(
        "UPDATE aws_cfn_stacks SET document=json_set(document,'$.Status','DELETE_IN_PROGRESS')",
        [],
    )
    .unwrap();
    assert_eq!(
        replay(&tx, "west", "demo", "request").unwrap().unwrap().id,
        "one"
    );
    for n in 0..122 {
        let resource = Resource {
            logical_id: format!("R{n}"),
            properties: serde_json::json!({"p":"hidden"}),
            ..Default::default()
        };
        append(
            &tx,
            &host,
            &record,
            Some(&resource),
            "DELETE_COMPLETE",
            "<&",
        )
        .unwrap();
    }
    let first = describe(&tx, "west", "demo", "", |_| Ok(())).unwrap();
    assert_eq!(first.matches("<member>").count(), 100);
    assert!(first.contains("<ResourceStatusReason>&lt;&amp;</ResourceStatusReason>"));
    assert!(!first.contains("hidden"));
    let cursor = first
        .split_once("<NextToken>")
        .unwrap()
        .1
        .split_once('<')
        .unwrap()
        .0;
    finish(&tx, &host, &record, true).unwrap();
    tx.execute("DELETE FROM aws_cfn_stacks", []).unwrap();
    assert!(describe(&tx, "west", "demo", "", |_| panic!()).is_err());
    assert!(describe(&tx, "east", "one", "", |_| panic!()).is_err());
    let second = describe(&tx, "west", "one", cursor, |_| Ok(())).unwrap();
    assert_eq!(second.matches("<member>").count(), 22);
    assert!(
        second.contains(">R21<") && !second.contains(">R22<") && !second.contains("<NextToken>")
    );
    let replacement = stack("two");
    records::insert(&tx, &replacement).unwrap();
    begin(&tx, &replacement).unwrap();
    assert_eq!(
        replay(&tx, "west", "demo", "request").unwrap().unwrap().id,
        "one"
    );
    assert!(replay(&tx, "west", "two", "request").unwrap().is_none());
    assert_eq!(
        describe(&tx, "west", "demo", cursor, |id| {
            assert_eq!(id, "two");
            Err(Error::denied("restricted"))
        })
        .unwrap_err()
        .1,
        "restricted"
    );
    assert_eq!(
        describe(&tx, "west", "demo", cursor, |_| Ok(()))
            .unwrap_err()
            .1,
        "Invalid NextToken for this stack generation."
    );
}

#[test]
fn retention_cascades_and_ignored_writes_abort() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Fixture::default();
    let tx = db.transaction().unwrap();
    for n in 0..101 {
        let record = stack(&n.to_string());
        begin(&tx, &record).unwrap();
        save_token(&tx, &record, "token").unwrap();
        finish(&tx, &host, &record, true).unwrap();
    }
    for table in [
        "aws_cfn_events",
        "aws_cfn_delete_tokens",
        "aws_cfn_event_history",
    ] {
        let count: i64 = tx
            .query_row(&format!("SELECT count(*) FROM {table}"), [], |r| r.get(0))
            .unwrap();
        assert_eq!(count, 100);
    }
    assert!(describe(&tx, "west", "0", "", |_| panic!()).is_err());
    tx.commit().unwrap();
    for trigger in [
        "DELETE ON aws_cfn_event_history",
        "INSERT ON aws_cfn_events",
    ] {
        let tx = db.transaction().unwrap();
        tx.execute_batch(&format!(
            "CREATE TRIGGER skip BEFORE {trigger} BEGIN SELECT RAISE(IGNORE); END;"
        ))
        .unwrap();
        let record = stack("bad");
        begin(&tx, &record).unwrap();
        assert_eq!(
            finish(&tx, &host, &record, true).unwrap_err().0,
            "InternalFailure"
        );
        drop(tx);
        assert!(describe(&db, "west", "bad", "", |_| panic!()).is_err());
    }
}
