use super::*;
use base64::{Engine, engine::general_purpose::STANDARD};
use md5::{Digest, Md5};
use std::{
    sync::atomic::{AtomicU64, Ordering},
    time::Duration,
};
use tenka_sim_core::Task;

struct Fixture(i64, AtomicU64);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        self.0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        bytes.fill(0);
        bytes[..8].copy_from_slice(&self.1.fetch_add(1, Ordering::Relaxed).to_be_bytes());
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected spawn")
    }
}

fn request(method: &str, body: &str) -> Input {
    http::Request::builder()
        .uri("/example?lifecycle")
        .method(method)
        .header("content-md5", STANDARD.encode(Md5::digest(body.as_bytes())))
        .body(body.as_bytes().to_vec())
        .unwrap()
}

const RULE: &str = "<Rule><ID>logs</ID><Filter><Prefix>logs/</Prefix></Filter><Status>Enabled</Status><Expiration><Days>7</Days></Expiration></Rule>";
fn config(inner: &str) -> String {
    format!(
        "<LifecycleConfiguration xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\">{inner}</LifecycleConfiguration>"
    )
}

#[test]
fn configuration_replaces_rules_and_preserves_shape() {
    let host = Fixture(0, AtomicU64::new(1));
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    tx.execute_batch("INSERT INTO buckets VALUES('example','us-east-1','');INSERT INTO aws_s3_config(bucket,status) VALUES('example','Suspended')").unwrap();
    let call = |method: &str, body: &str| {
        handle(
            &tx,
            &host,
            "example",
            &request(method, body),
            &[("lifecycle".into(), String::new())],
        )
    };
    assert_eq!(
        call("GET", "").unwrap_err().code,
        "NoSuchLifecycleConfiguration"
    );
    let doc = config(RULE);
    assert!(call("PUT", &doc).unwrap().body().is_empty());
    assert_eq!(
        call("GET", "").unwrap().body(),
        format!("{}{doc}", xml::HEADER).as_bytes()
    );
    let saved = || {
        tx.query_row(
            "SELECT lifecycle FROM aws_s3_config WHERE status='Suspended'",
            [],
            |r| r.get::<_, String>(0),
        )
        .unwrap()
    };
    assert_eq!(
        saved(),
        r#"[{"ID":"logs","Filter":{"Prefix":"logs/"},"Status":"Enabled","Expiration":{"Days":7}}]"#
    );
    for (bad, code) in [
        (config(""), "MalformedXML"),
        (doc.clone() + "<!--tail-->", "MalformedXML"),
        (config(&RULE.repeat(2)), "InvalidArgument"),
        (doc.replace("<Days>7", "<Days>-1"), "InvalidArgument"),
        (doc.replace("<Days>7", "<Days>bad"), "MalformedXML"),
        (doc.replace("<Days>7</Days>", "<Date/>"), "NotImplemented"),
        (doc.replace("<Filter>", "<Prefix/><Filter>"), "MalformedXML"),
        (
            doc.replace("<Expiration><Days>7</Days></Expiration>", ""),
            "InvalidRequest",
        ),
        (doc.replace("logs/", &"a".repeat(1025)), "InvalidRequest"),
        (
            doc.replace("logs</ID>", &format!("{}</ID>", "a".repeat(256))),
            "InvalidArgument",
        ),
    ] {
        assert_eq!(call("PUT", &bad).unwrap_err().code, code);
    }
    assert_eq!(
        call("GET", "").unwrap().body(),
        format!("{}{doc}", xml::HEADER).as_bytes()
    );
    let replacement = config(
        "<Rule><Prefix>old&amp;</Prefix><Status>Disabled</Status><Expiration><Days> +1 </Days></Expiration></Rule>",
    );
    call("PUT", &replacement).unwrap();
    assert_eq!(
        saved(),
        r#"[{"ID":"00000000000000010000000000000000","Prefix":"old\u0026","Status":"Disabled","Expiration":{"Days":1}}]"#
    );
    assert_eq!(call("DELETE", "").unwrap().status(), 204);
    assert_eq!(
        call("GET", "").unwrap_err().code,
        "NoSuchLifecycleConfiguration"
    );
}

#[test]
fn expiration_uses_strict_utc_boundary_and_isolates_failed_buckets() {
    let mut host = Fixture(8 * 86_400_000 - 1, AtomicU64::new(1));
    let mut db = crate::schema::test_db().unwrap();
    let doc = decode(&host, &request("PUT", &config(RULE))).unwrap();
    for (name, status) in [
        ("broken", ""),
        ("enabled", "Enabled"),
        ("plain", ""),
        ("suspended", "Suspended"),
    ] {
        db.execute("INSERT INTO buckets VALUES(?,'us-east-1','')", [name])
            .unwrap();
        db.execute(
            "INSERT INTO aws_s3_config(bucket,status,lifecycle) VALUES(?,?,?)",
            (name, status, &doc),
        )
        .unwrap();
        for (key, date) in [
            ("logs/old", "1970-01-01T23:59:59Z"),
            ("logs/exact", "1970-01-02T00:00:00Z"),
            ("Logs/old", "1970-01-01T00:00:00Z"),
        ] {
            db.execute(
                "INSERT INTO objects VALUES(?,?,'','',?,x'')",
                (name, key, date),
            )
            .unwrap();
        }
    }
    expire_objects(&mut db, &host).unwrap();
    assert_eq!(
        db.query_row("SELECT count(*) FROM objects", [], |r| r.get::<_, i64>(0))
            .unwrap(),
        12
    );
    db.execute_batch("UPDATE aws_s3_config SET lifecycle='{' WHERE bucket='broken'")
        .unwrap();
    host.0 += 1;
    for _ in 0..2 {
        assert!(expire_objects(&mut db, &host).is_err());
        assert_eq!(
            db.query_row("SELECT count(*) FROM objects", [], |r| r.get::<_, i64>(0))
                .unwrap(),
            9
        );
        assert_eq!(
            db.query_row(
                "SELECT count(*) FROM aws_s3_versions WHERE key='logs/old' AND marker=1",
                [],
                |r| r.get::<_, i64>(0)
            )
            .unwrap(),
            2
        );
        assert_eq!(
            db.query_row(
                "SELECT bucket FROM aws_s3_versions WHERE marker=0",
                [],
                |r| r.get::<_, String>(0)
            )
            .unwrap(),
            "enabled"
        );
    }
}

#[test]
fn sweeps_commit_first_five_hundred_and_rollback_a_later_failure() {
    let host = Fixture(10 * 86_400_000, AtomicU64::new(1));
    let mut db = crate::schema::test_db().unwrap();
    db.execute_batch("INSERT INTO buckets VALUES('example','us-east-1','');
        WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<502)
        INSERT INTO objects SELECT 'example',printf('logs/%04d',i),'','','1970-01-01T00:00:00Z',x'' FROM n;
        CREATE TRIGGER reject BEFORE DELETE ON objects WHEN old.key='logs/0502' BEGIN SELECT RAISE(ABORT,'error'); END").unwrap();
    let rules = decode(&host, &request("PUT", &config(RULE))).unwrap();
    db.execute(
        "INSERT INTO aws_s3_config(bucket,status,lifecycle) VALUES('example','',?)",
        [rules],
    )
    .unwrap();
    assert!(expire_objects(&mut db, &host).is_err());
    assert_eq!(
        db.query_row("SELECT count(*) FROM objects", [], |r| r.get::<_, i64>(0))
            .unwrap(),
        2
    );
    db.execute_batch(
        "DROP TRIGGER reject;
        CREATE TRIGGER ignored BEFORE DELETE ON objects BEGIN SELECT RAISE(IGNORE); END",
    )
    .unwrap();
    assert!(expire_objects(&mut db, &host).is_err());
    db.execute_batch("DROP TRIGGER ignored").unwrap();
    expire_objects(&mut db, &host).unwrap();
    assert!(
        !db.prepare("SELECT 1 FROM objects")
            .unwrap()
            .exists([])
            .unwrap()
    );
}

#[test]
fn lifecycle_decode_uses_local_names_and_ignores_directives_without_resolving_entities() {
    let doc = config(RULE);
    for valid in [
        format!("<!DOCTYPE LifecycleConfiguration>{doc}"),
        format!("<!DOCTYPE LifecycleConfiguration SYSTEM 'urn:ignored'>{doc}"),
        format!("<!DOCTYPE LifecycleConfiguration [<!ENTITY ignored '>'>]>{doc}"),
        doc.replace("Rule>", "s3:Rule>"),
        doc.replace("LifecycleConfiguration", "s3:LifecycleConfiguration"),
        doc.replace("<Rule>", "<Rule xmlns='other' s3:attr='>'>"),
        doc.replace("logs/", "<![CDATA[logs/]]>"),
        doc.replace("Enabled", "En<!ignored>abled"),
    ] {
        let entries = document::parse(valid.as_bytes()).unwrap();
        assert_eq!(
            document::render(&entries).body(),
            format!("{}{doc}", xml::HEADER).as_bytes()
        );
    }
    for invalid in [
        format!("<!DOCTYPE LifecycleConfiguration {doc}"),
        format!("{doc}<!ignored>"),
        doc.replace("<Rule>", "<s3:Rule>"),
        doc.replace("<Rule>", "<Rule attr='&missing;'>"),
        format!(
            "<!DOCTYPE LifecycleConfiguration [<!ENTITY name 'logs'>]>{}",
            doc.replace("logs/", "&name;/")
        ),
    ] {
        assert!(document::parse(invalid.as_bytes()).is_none());
    }
}

#[test]
fn shutdown_releases_database_after_a_committed_batch() {
    let host = Fixture(10 * 86_400_000, AtomicU64::new(1));
    let db = crate::schema::test_db().unwrap();
    db.execute_batch("INSERT INTO buckets VALUES('example','us-east-1','');
        WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<501)
        INSERT INTO objects SELECT 'example',printf('logs/%04d',i),'','','1970-01-01T00:00:00Z',x'' FROM n;").unwrap();
    let rules = decode(&host, &request("PUT", &config(RULE))).unwrap();
    db.execute(
        "INSERT INTO aws_s3_config(bucket,status,lifecycle) VALUES('example','',?)",
        [rules],
    )
    .unwrap();
    let state = std::sync::Mutex::new(db);
    let count = || {
        let db = state.try_lock().expect("database released between batches");
        assert!(db.is_autocommit());
        db.query_row("SELECT count(*) FROM objects", [], |r| r.get::<_, i64>(0))
            .unwrap()
    };
    expire_until(&state, &host, || count() == 1).unwrap();
    assert_eq!(count(), 1);
    expire_until(&state, &host, || false).unwrap();
    assert_eq!(count(), 0);
}
