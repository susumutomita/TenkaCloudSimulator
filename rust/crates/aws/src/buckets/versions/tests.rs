use super::*;
use std::{
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::Task;

#[derive(Default)]
struct Fixture(AtomicU8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        123
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, buf: &mut [u8]) -> Result<(), String> {
        buf.fill(self.0.fetch_add(1, Ordering::Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
}

fn setup() -> (rusqlite::Connection, Fixture) {
    let mut db = crate::schema::test_db().unwrap();
    let host = Fixture::default();
    let tx = db.transaction().unwrap();
    super::super::state::create(&tx, &host, "example", "us-east-1").unwrap();
    tx.commit().unwrap();
    (db, host)
}

fn input() -> Write<'static> {
    Write {
        content_type: b"text/plain",
        etag: "\"first\"",
        attributes: r#"{"user":{"test":"meta"}}"#,
        data: b"body",
        ..Write::default()
    }
}

fn current(db: &rusqlite::Connection) -> Option<Vec<u8>> {
    db.query_row(
        "SELECT data FROM objects WHERE bucket='example' AND key='key'",
        [],
        |r| r.get(0),
    )
    .optional()
    .unwrap()
}

#[test]
fn legacy_import_and_suspended_replacement() {
    let (mut db, host) = setup();
    let tx = db.transaction().unwrap();
    tx.execute_batch("INSERT INTO objects VALUES('example','key','text/plain','old','2018-03-01T12:00:00Z',X'61');").unwrap();
    assert_eq!(get(&tx, "example", "key", "").unwrap().id, "");
    assert_eq!(get(&tx, "example", "key", "null").unwrap().data, b"a");
    tx.execute_batch(
        "UPDATE aws_s3_config SET status='Enabled',default_storage_class='INTELLIGENT_TIERING'",
    )
    .unwrap();
    let first = put(
        &tx,
        &host,
        "example",
        "key",
        Write {
            if_match: "old",
            ..input()
        },
    )
    .unwrap();
    assert_eq!(first.id, "00".repeat(16));
    assert_eq!(first.class, "INTELLIGENT_TIERING");
    assert_eq!(first, get(&tx, "example", "key", "").unwrap());
    let removal = delete(&tx, &host, "example", "key", "").unwrap();
    assert!(removal.marker);
    assert_eq!(removal.id, "01".repeat(16));
    assert!(get(&tx, "example", "key", "").unwrap().marker);
    assert_eq!(current(&tx), None);
    assert!(
        delete(&tx, &host, "example", "key", &removal.id)
            .unwrap()
            .marker
    );
    assert_eq!(current(&tx).unwrap(), b"body");
    tx.execute_batch(
        "UPDATE aws_s3_config SET status='Suspended',default_storage_class='STANDARD'",
    )
    .unwrap();
    let marker = delete(&tx, &host, "example", "key", "").unwrap();
    assert_eq!(marker.id, "null");
    assert!(get(&tx, "example", "key", "null").unwrap().marker);
    let replacement = put(
        &tx,
        &host,
        "example",
        "key",
        Write {
            if_none: "*",
            data: b"",
            ..input()
        },
    )
    .unwrap();
    assert_eq!(replacement.id, "null");
    assert_eq!(replacement.class, "STANDARD");
    assert_eq!(current(&tx), Some(vec![]));
    delete(&tx, &host, "example", "key", "null").unwrap();
    assert_eq!(first, get(&tx, "example", "key", "").unwrap());
    assert_eq!(current(&tx).unwrap(), b"body");
}

#[test]
fn conditions_and_idempotent_delete() {
    let (mut db, host) = setup();
    let tx = db.transaction().unwrap();
    assert_eq!(
        get(&tx, "missing", "key", "").unwrap_err().code,
        "NoSuchBucket"
    );
    assert_eq!(
        get(&tx, "example", "key", "").unwrap_err().code,
        "NoSuchKey"
    );
    assert_eq!(
        get(&tx, "example", "key", "missing").unwrap_err().code,
        "NoSuchVersion"
    );
    let first = put(&tx, &host, "example", "key", input()).unwrap();
    assert_eq!(first.id, "");
    for write in [
        Write {
            if_match: "bad",
            ..input()
        },
        Write {
            if_none: "\"first\"",
            ..input()
        },
    ] {
        assert_eq!(
            put(&tx, &host, "example", "key", write).unwrap_err().code,
            "PreconditionFailed"
        );
    }
    assert_eq!(
        delete(&tx, &host, "example", "key", "missing").unwrap().id,
        "missing"
    );
    assert_eq!(get(&tx, "example", "key", "").unwrap(), first);
    for _ in 0..2 {
        assert!(!delete(&tx, &host, "example", "key", "").unwrap().marker);
        assert_eq!(current(&tx), None);
    }
}

#[test]
fn quota_counts_parts_and_untouched_legacy_rows_but_releases_null_version() {
    let (mut db, host) = setup();
    let tx = db.transaction().unwrap();
    tx.execute_batch("INSERT INTO aws_s3_uploads(id,bucket,key,content_type,initiated) VALUES('a','example','pending','','');
    INSERT INTO aws_s3_parts(upload,number,etag,modified,data) VALUES('a',1,'','',X'');
    WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<9998)
    INSERT INTO objects SELECT 'example',i,'','','2018-03-01T12:00:00Z',X'' FROM n;").unwrap();
    put(&tx, &host, "example", "key", input()).unwrap();
    put(&tx, &host, "example", "key", input()).unwrap();
    tx.execute_batch("UPDATE aws_s3_config SET status='Enabled'")
        .unwrap();
    assert_eq!(
        delete(&tx, &host, "example", "key", "").unwrap_err().code,
        "ServiceUnavailable"
    );
    assert_eq!(
        put(&tx, &host, "example", "key", input()).unwrap_err().code,
        "ServiceUnavailable"
    );
    assert_eq!(current(&tx).unwrap(), b"body");
}

#[test]
fn rejected_writes_roll_back_current_view_and_history() {
    let (mut db, host) = setup();
    let tx = db.transaction().unwrap();
    let first = put(&tx, &host, "example", "key", input()).unwrap();
    tx.commit().unwrap();
    for table in ["aws_s3_versions", "objects"] {
        let tx = db.transaction().unwrap();
        tx.execute_batch(&format!(
            "CREATE TRIGGER ignored BEFORE INSERT ON {table} BEGIN SELECT RAISE(IGNORE); END"
        ))
        .unwrap();
        assert_eq!(
            put(
                &tx,
                &host,
                "example",
                "key",
                Write {
                    data: b"new",
                    ..input()
                }
            )
            .unwrap_err()
            .message,
            "Multipart state write was not acknowledged."
        );
        tx.rollback().unwrap();
        assert_eq!(current(&db).unwrap(), b"body");
        assert_eq!(
            get(&db.transaction().unwrap(), "example", "key", "").unwrap(),
            first
        );
    }
}

#[test]
fn malformed_saved_attributes_fail_before_preconditions() {
    let (mut db, host) = setup();
    let tx = db.transaction().unwrap();
    put(&tx, &host, "example", "key", input()).unwrap();
    tx.execute_batch("UPDATE aws_s3_versions SET attributes='{'")
        .unwrap();
    assert_eq!(
        put(
            &tx,
            &host,
            "example",
            "key",
            Write {
                if_match: "wrong",
                ..input()
            }
        )
        .unwrap_err()
        .message,
        "Saved S3 object attributes are invalid."
    );
}

#[test]
fn content_type_retains_raw_header_bytes_as_sqlite_text() {
    let (mut db, host) = setup();
    let tx = db.transaction().unwrap();
    let raw = b"text/\xff\x80";
    let v = put(
        &tx,
        &host,
        "example",
        "key",
        Write {
            content_type: raw,
            ..input()
        },
    )
    .unwrap();
    assert_eq!(v.content_type, raw);
    assert_eq!(get(&tx, "example", "key", "").unwrap(), v);
    for table in ["objects", "aws_s3_versions"] {
        let sql = format!(
            "SELECT typeof(content_type),hex(content_type) FROM {table}
            WHERE bucket='example' AND key='key'"
        );
        let (kind, hex): (String, String) = tx
            .query_row(&sql, [], |row| Ok((row.get(0)?, row.get(1)?)))
            .unwrap();
        assert_eq!(kind, "text");
        assert_eq!(hex, "746578742FFF80");
    }
    tx.execute("DELETE FROM aws_s3_versions", []).unwrap();
    // Legacy rows retain the type, but have no saved metadata.
    let v = Version {
        attributes: "{}".into(),
        ..v
    };
    assert_eq!(get(&tx, "example", "key", "").unwrap(), v);
}
