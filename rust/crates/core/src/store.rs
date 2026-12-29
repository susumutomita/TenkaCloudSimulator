//! Bucket and object state shared by trusted in-process providers.
//! The caller chooses the team database and enforces authorization.
use crate::{Host, clock, schema::Database};
use md5::{Digest, Md5};
use rusqlite::{OptionalExtension, Row, Transaction, TransactionBehavior, params};
use serde::Serialize;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub use rules::{MAX_BUCKETS, MAX_OBJECT_BYTES, MAX_OBJECTS, MAX_STORED_BYTES};
use tenka_sim_rules::store as rules;

impl From<rules::Error> for Error {
    fn from(reason: rules::Error) -> Self {
        Self::new(reason.code, reason.message)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Error {
    pub code: &'static str,
    pub message: &'static str,
}

impl std::fmt::Display for Error {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(self.message)
    }
}
impl std::error::Error for Error {}

impl Error {
    const fn new(code: &'static str, message: &'static str) -> Self {
        Self { code, message }
    }
    const INTERNAL: Self = Self::new("InternalError", "Simulator state operation failed.");
}

impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::INTERNAL
    }
}

type Result<T> = std::result::Result<T, Error>;

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Object {
    pub key: String,
    pub size: usize,
    pub etag: String,
    pub modified: String,
    pub content_type: String,
    /// Present only on Get, never included in serialized metadata.
    #[serde(skip)]
    pub data: Option<Vec<u8>>,
}

#[derive(Debug, Serialize)]
pub struct Bucket {
    pub name: String,
    pub region: String,
    pub created: String,
    pub objects: Vec<Object>,
}

fn timestamp(row: &Row<'_>, index: usize) -> rusqlite::Result<String> {
    let text: String = row.get(index)?;
    OffsetDateTime::parse(&text, &Rfc3339).map_err(|err| {
        rusqlite::Error::FromSqlConversionFailure(index, rusqlite::types::Type::Text, Box::new(err))
    })?;
    Ok(text)
}

fn bucket_row(row: &Row<'_>) -> rusqlite::Result<Bucket> {
    Ok(Bucket {
        name: row.get(0)?,
        region: row.get(1)?,
        created: timestamp(row, 2)?,
        objects: Vec::new(),
    })
}

fn object_row(row: &Row<'_>) -> rusqlite::Result<Object> {
    Ok(Object {
        key: row.get(0)?,
        size: row.get::<_, u32>(1)? as usize,
        etag: row.get(2)?,
        modified: timestamp(row, 3)?,
        content_type: row.get(4)?,
        data: None,
    })
}

fn require_bucket(tx: &Transaction<'_>, name: &str) -> Result<()> {
    let row = tx
        .query_row("SELECT 1 FROM buckets WHERE name=?", [name], |_| Ok(()))
        .optional()?;
    rules::bucket(row).map_err(Into::into)
}

/// Borrow the connection for the duration of a request. Closing it while
/// an operation is in progress is excluded by the exclusive borrow.
pub struct Store<'a> {
    db: &'a mut Database,
    host: &'a dyn Host,
}

impl<'a> Store<'a> {
    pub fn new(db: &'a mut Database, host: &'a dyn Host) -> Self {
        Self { db, host }
    }

    fn transaction<T>(&mut self, perform: impl FnOnce(&Transaction<'_>) -> Result<T>) -> Result<T> {
        let run = || {
            let tx = self
                .db
                .transaction_with_behavior(TransactionBehavior::Immediate)?;
            let output = perform(&tx)?;
            tx.commit()?;
            Ok(output)
        };
        run().inspect_err(|err| {
            if *err == Error::INTERNAL {
                self.host.log("simulator state operation failed");
            }
        })
    }

    pub fn create(&mut self, name: &str, region: &str) -> Result<()> {
        let host = self.host;
        self.transaction(|tx| {
            let existing: Option<String> = tx
                .query_row("SELECT region FROM buckets WHERE name=?", [name], |r| {
                    r.get(0)
                })
                .optional()?;
            rules::create(existing.as_deref(), region)?;
            let count: i64 = tx.query_row("SELECT count(*) FROM buckets", [], |r| r.get(0))?;
            rules::bucket_capacity(count)?;
            let created = clock::timestamp(host).map_err(|_| Error::INTERNAL)?;
            tx.execute(
                "INSERT INTO buckets VALUES(?,?,?)",
                [name, region, &created],
            )?;
            Ok(())
        })
    }

    pub fn buckets(&self) -> Result<Vec<Bucket>> {
        Self::buckets_in(self.db, self.host)
    }

    /// List from the snapshot against which access was checked.
    pub fn buckets_in(db: &Database, host: &dyn Host) -> Result<Vec<Bucket>> {
        let list = || -> rusqlite::Result<Vec<Bucket>> {
            db.prepare("SELECT name,region,created FROM buckets ORDER BY name")?
                .query_map([], bucket_row)?
                .collect()
        };
        list().map_err(|_| {
            host.log("simulator state operation failed");
            Error::INTERNAL
        })
    }

    pub fn bucket(&mut self, name: &str) -> Result<Bucket> {
        self.bucket_context(name, || false)
    }

    /// Observe cancellation before taking the snapshot and between rows.
    /// The owner of the connection may also interrupt an active SQLite call.
    pub fn bucket_context(&mut self, name: &str, cancelled: impl Fn() -> bool) -> Result<Bucket> {
        if cancelled() {
            return Err(Error::INTERNAL);
        }
        self.transaction(|tx| {
            let row = tx
                .query_row(
                    "SELECT name,region,created FROM buckets WHERE name=?",
                    [name],
                    bucket_row,
                )
                .optional()?;
            let mut bucket = rules::bucket(row)?;
            let mut stmt = tx.prepare(
                "SELECT key,length(data),etag,modified,content_type
                 FROM objects WHERE bucket=? ORDER BY key",
            )?;
            for object in stmt.query_map([name], object_row)? {
                if cancelled() {
                    return Err(Error::INTERNAL);
                }
                bucket.objects.push(object?);
            }
            if cancelled() {
                return Err(Error::INTERNAL);
            }
            Ok(bucket)
        })
    }

    pub fn delete_bucket(&mut self, name: &str) -> Result<()> {
        self.transaction(|tx| {
            require_bucket(tx, name)?;
            rules::delete_bucket(
                tx.prepare("SELECT 1 FROM objects WHERE bucket=?")?
                    .exists([name])?,
            )?;
            tx.execute("DELETE FROM buckets WHERE name=?", [name])?;
            Ok(())
        })
    }

    pub fn put(
        &mut self,
        name: &str,
        key: &str,
        content_type: &str,
        data: &[u8],
        if_match: &str,
        if_none_match: &str,
    ) -> Result<Object> {
        rules::object_size(data.len())?;
        let host = self.host;
        self.transaction(|tx| {
            require_bucket(tx, name)?;
            let old: Option<(String, i64)> = tx
                .query_row(
                    "SELECT etag,length(data) FROM objects
                 WHERE bucket=? AND key=?",
                    [name, key],
                    |r| Ok((r.get(0)?, r.get(1)?)),
                )
                .optional()?;
            rules::preconditions(
                old.as_ref().map(|(etag, _)| etag.as_str()),
                if_match,
                if_none_match,
            )?;
            let (total, count): (i64, i64) = tx.query_row(
                "SELECT coalesce(sum(length(data)),0),count(*)
                 FROM objects",
                [],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )?;
            rules::capacity(total, count, old.map(|(_, size)| size), data.len())?;
            // Wire-compatible ETag only. This is not an authentication hash.
            let etag = format!("\"{:x}\"", Md5::digest(data));
            let modified = clock::timestamp(host).map_err(|_| Error::INTERNAL)?;
            tx.execute(
                "INSERT INTO objects(bucket,key,content_type,etag,modified,data)
                VALUES(?,?,?,?,?,?)
                ON CONFLICT(bucket,key) DO UPDATE SET content_type=excluded.content_type,
                etag=excluded.etag,modified=excluded.modified,data=excluded.data",
                params![name, key, content_type, etag, modified, data],
            )?;
            Ok(Object {
                key: key.to_owned(),
                size: data.len(),
                etag,
                modified,
                content_type: content_type.to_owned(),
                data: None,
            })
        })
    }

    pub fn get(&mut self, name: &str, key: &str) -> Result<Object> {
        self.transaction(|tx| {
            require_bucket(tx, name)?;
            let row = tx
                .query_row(
                    "SELECT key,length(data),etag,modified,content_type,data
                 FROM objects WHERE bucket=? AND key=?",
                    [name, key],
                    |r| {
                        let mut object = object_row(r)?;
                        object.data = Some(r.get(5)?);
                        Ok(object)
                    },
                )
                .optional()?;
            rules::object(row).map_err(Into::into)
        })
    }

    pub fn delete(&mut self, name: &str, key: &str) -> Result<()> {
        self.transaction(|tx| {
            require_bucket(tx, name)?;
            tx.execute("DELETE FROM objects WHERE bucket=? AND key=?", [name, key])?;
            Ok(())
        })
    }

    pub fn foreign_key_check(&self) -> Result<()> {
        if self.db.prepare("PRAGMA foreign_key_check")?.exists([])? {
            return Err(Error::new(
                "InternalError",
                "foreign key invariant violated",
            ));
        }
        Ok(())
    }
}

/// The caller owns authorization and the surrounding transaction. Missing,
/// differently scoped and oversized objects all yield QueryReturnedNoRows.
pub fn read_object_snapshot(
    tx: &Transaction<'_>,
    region: &str,
    bucket: &str,
    key: &str,
    max_bytes: i64,
) -> rusqlite::Result<Vec<u8>> {
    tx.query_row(
        "SELECT o.data FROM objects o JOIN buckets b ON b.name=o.bucket
        WHERE b.region=? AND b.name=? AND o.key=? AND length(o.data)<=?",
        params![region, bucket, key, max_bytes],
        |r| r.get(0),
    )
}

#[cfg(all(test, not(target_family = "wasm")))]
mod tests {
    use super::*;
    use crate::{Task, schema};
    use std::{sync::Barrier, time::Duration};

    struct Clock;

    impl Host for Clock {
        fn unix_millis(&self) -> i64 {
            0
        }
        fn unix_nanos(&self) -> i128 {
            123
        }
        fn elapsed(&self) -> Duration {
            Duration::ZERO
        }
        fn log(&self, _: &str) {}
        fn random(&self, _: &mut [u8]) -> std::result::Result<(), String> {
            panic!("object storage should not draw entropy")
        }
        fn sleep(&self, _: Duration) -> Task {
            panic!("unexpected sleep")
        }
        fn spawn(&self, _: Task) {
            panic!("unexpected background task")
        }
    }

    #[test]
    #[expect(
        clippy::disallowed_methods,
        reason = "race two independent native SQLite connections"
    )]
    fn conditional_create_has_one_winner_across_connections() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("state.db");
        let mut a = schema::unbound_file(&path).unwrap();
        let mut b = schema::unbound_file(&path).unwrap();
        Store::new(&mut a, &Clock)
            .create("bucket", "region")
            .unwrap();
        let barrier = Barrier::new(2);
        let put = |db: &mut Database| {
            barrier.wait();
            Store::new(db, &Clock).put("bucket", "key", "text/plain", b"winner", "", "*")
        };
        let result = std::thread::scope(|scope| {
            let peer = scope.spawn(|| put(&mut b));
            [put(&mut a), peer.join().unwrap()]
        });
        assert_eq!(result.iter().filter(|r| r.is_ok()).count(), 1);
        assert_eq!(
            result.into_iter().find_map(|r| r.err()).unwrap().code,
            "PreconditionFailed"
        );
        let mut store = Store::new(&mut a, &Clock);
        assert_eq!(
            store.delete_bucket("bucket").unwrap_err().code,
            "BucketNotEmpty"
        );
        store.foreign_key_check().unwrap();
        assert_eq!(store.get("bucket", "key").unwrap().data.unwrap(), b"winner");
    }

    #[test]
    fn missing_bucket_precedes_missing_object() {
        let mut db = schema::unbound_memory().unwrap();
        let mut store = Store::new(&mut db, &Clock);
        assert_eq!(store.bucket("b").unwrap_err().code, "NoSuchBucket");
        assert_eq!(store.get("b", "k").unwrap_err().code, "NoSuchBucket");
        assert_eq!(store.delete("b", "k").unwrap_err().code, "NoSuchBucket");
        store.create("b", "east").unwrap();
        assert_eq!(store.get("b", "k").unwrap_err().code, "NoSuchKey");
        store.delete("b", "k").unwrap();
    }

    #[test]
    fn snapshots_use_the_callers_transaction_and_bound_the_blob() {
        let mut db = schema::unbound_memory().unwrap();
        let mut store = Store::new(&mut db, &Clock);
        store.create("b", "east").unwrap();
        let empty = store.put("b", "k", "text/plain", b"", "", "").unwrap();
        assert_eq!(empty.etag, "\"d41d8cd98f00b204e9800998ecf8427e\"");
        assert_eq!(empty.modified, "1970-01-01T00:00:00.000000123Z");
        let tx = db.transaction().unwrap();
        tx.execute("UPDATE objects SET data=?", [b"new"]).unwrap();
        assert_eq!(
            read_object_snapshot(&tx, "east", "b", "k", 3).unwrap(),
            b"new"
        );
        for (region, key, limit) in [("east", "k", 2), ("west", "k", 3), ("east", "missing", 3)] {
            assert!(matches!(
                read_object_snapshot(&tx, region, "b", key, limit),
                Err(rusqlite::Error::QueryReturnedNoRows)
            ));
        }
        tx.rollback().unwrap();
        let mut store = Store::new(&mut db, &Clock);
        assert_eq!(store.get("b", "k").unwrap().data, Some(Vec::new()));
        assert!(store.bucket("b").unwrap().objects[0].data.is_none());
    }

    #[test]
    fn failed_writes_and_cancelled_lists_keep_prior_state() {
        let mut db = schema::unbound_memory().unwrap();
        let mut store = Store::new(&mut db, &Clock);
        store.create("b", "east").unwrap();
        let old = store
            .put("b", "k", "text/plain", b"original", "", "")
            .unwrap();
        db.execute_batch("CREATE TRIGGER reject BEFORE UPDATE ON objects BEGIN SELECT RAISE(ABORT,'reject'); END;").unwrap();
        let mut store = Store::new(&mut db, &Clock);
        let err = store
            .put("b", "k", "text/plain", b"changed", &old.etag, "")
            .unwrap_err();
        assert_eq!(err, Error::INTERNAL);
        let checks = std::cell::Cell::new(0);
        assert!(
            store
                .bucket_context("b", || checks.replace(checks.get() + 1) > 0)
                .is_err()
        );
        assert_eq!(store.get("b", "k").unwrap().data.unwrap(), b"original");
        db.execute_batch("DROP TRIGGER reject; UPDATE objects SET modified='invalid'")
            .unwrap();
        let mut store = Store::new(&mut db, &Clock);
        assert_eq!(store.bucket("b").unwrap_err(), Error::INTERNAL);
        assert_eq!(store.get("b", "k").unwrap_err(), Error::INTERNAL);
    }

    #[test]
    fn full_store_allows_replacement_but_never_a_net_increase() {
        let mut db = schema::unbound_memory().unwrap();
        let mut store = Store::new(&mut db, &Clock);
        store.create("b", "east").unwrap();
        let too_big = vec![0; MAX_OBJECT_BYTES + 1];
        assert_eq!(
            store.put("b", "x", "", &too_big, "", "").unwrap_err().code,
            "EntityTooLarge"
        );
        // Seed 8 maximum-size blobs in SQL without retaining their bytes in Rust.
        db.execute_batch("WITH RECURSIVE ids(k) AS (SELECT 1 UNION ALL SELECT k+1 FROM ids WHERE k<8)
            INSERT INTO objects SELECT 'b',k,'','tag','1970-01-01T00:00:00Z',zeroblob(8388608) FROM ids;").unwrap();
        let mut store = Store::new(&mut db, &Clock);
        assert_eq!(
            store.put("b", "next", "", b"1", "", "").unwrap_err().code,
            "ServiceUnavailable"
        );
        store.put("b", "1", "", b"1", "tag", "").unwrap();
        store.put("b", "next", "", b"1", "", "").unwrap();
    }
}
