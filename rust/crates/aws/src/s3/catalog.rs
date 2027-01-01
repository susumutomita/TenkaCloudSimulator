//! Catalog output goes through the native S3 version store in the caller's
//! transaction, so the job and its output can be rolled back together.
use super::versions::{self, Write};
use md5::{Digest, Md5};
use rusqlite::{OptionalExtension, Transaction};
use tenka_sim_core::Host;
use tenka_sim_rules::{buckets::objects::valid, store::MAX_OBJECT_BYTES};

#[derive(Debug, PartialEq, Eq)]
pub enum ObjectError {
    Refused(String),
    Internal,
}

pub fn check_bucket(tx: &Transaction<'_>, region: &str, bucket: &str) -> Result<(), ObjectError> {
    let home: Option<String> = tx
        .query_row("SELECT region FROM buckets WHERE name=?", [bucket], |r| {
            r.get(0)
        })
        .optional()
        .map_err(|_| ObjectError::Internal)?;
    if home.as_deref() != Some(region) {
        return Err(ObjectError::Refused(
            "The output bucket must exist in this Region.".into(),
        ));
    }
    Ok(())
}

/// The objects whose keys start with the prefix, by key, and at most one more
/// than the limit.
pub fn with_prefix(
    tx: &Transaction<'_>,
    bucket: &str,
    prefix: &str,
    limit: usize,
) -> rusqlite::Result<Vec<(String, Vec<u8>)>> {
    let rows = i64::try_from(limit).unwrap_or(i64::MAX).saturating_add(1);
    tx.prepare(
        "SELECT key,data FROM objects WHERE bucket=?1 AND substr(key,1,length(?2))=?2
         ORDER BY key LIMIT ?3",
    )?
    .query_map(rusqlite::params![bucket, prefix, rows], |row| {
        Ok((row.get(0)?, row.get(1)?))
    })?
    .collect()
}

/// What a reader of one version finds.
pub enum Found {
    Missing,
    TooLarge,
    Data(Vec<u8>),
}

/// A version of an object, the current one without a version ID. Its size is
/// known before its bytes are read.
pub fn version(
    tx: &Transaction<'_>,
    region: &str,
    (bucket, key, version): (&str, &str, &str),
    limit: i64,
) -> Result<Found, ObjectError> {
    match check_bucket(tx, region, bucket) {
        Ok(()) => {}
        Err(ObjectError::Refused(_)) => return Ok(Found::Missing),
        Err(error) => return Err(error),
    }
    versions::import(tx, bucket, key).map_err(|_| ObjectError::Internal)?;
    let found = tx
        .query_row(
            "SELECT seq,length(data) FROM aws_s3_versions
             WHERE bucket=?1 AND key=?2 AND (?3='' OR version=?3) ORDER BY seq DESC LIMIT 1",
            [bucket, key, version],
            |row| Ok((row.get::<_, i64>(0)?, row.get::<_, i64>(1)?)),
        )
        .optional()
        .map_err(|_| ObjectError::Internal)?;
    let Some((seq, size)) = found else {
        return Ok(Found::Missing);
    };
    if size > limit {
        return Ok(Found::TooLarge);
    }
    tx.query_row(
        "SELECT marker,data FROM aws_s3_versions WHERE seq=?",
        [seq],
        |row| {
            Ok(if row.get(0)? {
                Found::Missing
            } else {
                Found::Data(row.get(1)?)
            })
        },
    )
    .map_err(|_| ObjectError::Internal)
}

pub fn write_json(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    bucket: &str,
    key: &str,
    data: &[u8],
) -> Result<(), ObjectError> {
    write(tx, host, region, bucket, key, "application/json", data)
}

pub fn write(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    bucket: &str,
    key: &str,
    content_type: &str,
    data: &[u8],
) -> Result<(), ObjectError> {
    check_bucket(tx, region, bucket)?;
    if !(1..=1024).contains(&key.len()) || !valid(key) || data.len() > MAX_OBJECT_BYTES {
        return Err(ObjectError::Refused(
            "An output object needs a printable UTF-8 key of at most 1024 bytes and holds at most 8 MiB.".into(),
        ));
    }
    let etag = format!("\"{:x}\"", Md5::digest(data));
    let write = Write {
        content_type: content_type.as_bytes(),
        etag: &etag,
        attributes: "{}",
        data,
        ..Write::default()
    };
    versions::put(tx, host, bucket, key, write).map_err(|error| {
        // Native modeled errors include some with code InternalError. Only
        // adapter failures (SQL, clock, entropy) carry the generic sentinel.
        if error == super::internal() {
            ObjectError::Internal
        } else {
            ObjectError::Refused(error.message.into_owned())
        }
    })?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::buckets::state;
    use std::time::Duration;
    use tenka_sim_core::Task;

    struct Fixed;
    impl Host for Fixed {
        fn unix_millis(&self) -> i64 {
            123
        }
        fn elapsed(&self) -> Duration {
            Duration::ZERO
        }
        fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
            bytes.fill(1);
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

    const HOME: &str = "us-east-1";
    const BUCKET: &str = "example";
    fn write(tx: &Transaction<'_>, key: &str, data: &[u8]) -> Result<(), ObjectError> {
        write_json(tx, &Fixed, HOME, BUCKET, key, data)
    }

    #[test]
    fn bucket_region_precedes_key_and_size() {
        let mut db = crate::schema::test_db().unwrap();
        let tx = db.transaction().unwrap();
        let missing = ObjectError::Refused("The output bucket must exist in this Region.".into());
        assert_eq!(write(&tx, "", b"").unwrap_err(), missing);
        state::create(&tx, &Fixed, BUCKET, HOME).unwrap();
        assert_eq!(check_bucket(&tx, "us-west-2", BUCKET).unwrap_err(), missing);
        let invalid = ObjectError::Refused(
            "An output object needs a printable UTF-8 key of at most 1024 bytes and holds at most 8 MiB.".into(),
        );
        for key in ["", "a\n", "\u{ffff}", &"é".repeat(513)] {
            assert_eq!(write(&tx, key, b"{}").unwrap_err(), invalid);
        }
        assert_eq!(
            write(&tx, "k", &vec![0; MAX_OBJECT_BYTES + 1]).unwrap_err(),
            invalid
        );
    }

    #[test]
    fn version_and_current_view_share_job_transaction() {
        let mut db = crate::schema::test_db().unwrap();
        let tx = db.transaction().unwrap();
        state::create(&tx, &Fixed, BUCKET, HOME).unwrap();
        tx.execute(
            "UPDATE aws_s3_config SET status='Enabled',default_storage_class='INTELLIGENT_TIERING'",
            [],
        )
        .unwrap();
        tx.commit().unwrap();

        let tx = db.transaction().unwrap();
        let key = "é".repeat(512);
        write(&tx, &key, b"{}").unwrap();
        let version = versions::get(&tx, BUCKET, &key, "").unwrap();
        assert_eq!(version.id, "01".repeat(16));
        assert_eq!(version.class, "INTELLIGENT_TIERING");
        assert_eq!(version.content_type, b"application/json");
        assert_eq!(version.etag, "\"99914b932bd37a50b983c5e7c90ae93b\"");
        assert_eq!(version.attributes, "{}");
        let current: Vec<u8> = tx
            .query_row(
                "SELECT data FROM objects WHERE bucket=? AND key=?",
                [BUCKET, &key],
                |r| r.get(0),
            )
            .unwrap();
        assert_eq!(current, b"{}");
        tx.rollback().unwrap();
        let count: i64 = db
            .query_row(
                "SELECT (SELECT count(*) FROM objects)+(SELECT count(*) FROM aws_s3_versions)",
                [],
                |r| r.get(0),
            )
            .unwrap();
        assert_eq!(count, 0);
    }

    #[test]
    fn modeled_refusal_is_distinct_from_sql_failure() {
        let mut db = crate::schema::test_db().unwrap();
        let tx = db.transaction().unwrap();
        state::create(&tx, &Fixed, BUCKET, HOME).unwrap();
        tx.execute_batch(
            "CREATE TRIGGER ignored BEFORE INSERT ON aws_s3_versions
            BEGIN SELECT RAISE(IGNORE); END;",
        )
        .unwrap();
        assert_eq!(
            write(&tx, "k", b"{}"),
            Err(ObjectError::Refused(
                "Multipart state write was not acknowledged.".into()
            ))
        );
        tx.execute_batch(
            "DROP TRIGGER ignored;
            CREATE TRIGGER aborted BEFORE INSERT ON aws_s3_versions
            BEGIN SELECT RAISE(ABORT,'failed'); END;",
        )
        .unwrap();
        assert_eq!(write(&tx, "k", b"{}"), Err(ObjectError::Internal));
    }
}
