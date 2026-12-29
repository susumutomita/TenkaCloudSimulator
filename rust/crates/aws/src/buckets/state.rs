use super::{Failure, Host, internal};
use rusqlite::{Connection, OptionalExtension, TransactionBehavior};
use tenka_sim_core::{
    clock,
    store::{Bucket, Store},
};
use tenka_sim_rules::{buckets, store};

const BLOCK_PUBLIC_ACCESS: &str = r#"{"BlockPublicAcls":true,"IgnorePublicAcls":true,"BlockPublicPolicy":true,"RestrictPublicBuckets":true}"#;

pub(super) fn list(db: &mut Connection, host: &dyn Host) -> Result<Vec<Bucket>, Failure> {
    Store::new(db, host).buckets().map_err(|_| internal())
}

// The generic store does not own aws_s3_config. Insert both rows atomically
// using its duplicate and capacity rules, including their evaluation order.
pub(super) fn create(
    db: &mut Connection,
    host: &dyn Host,
    name: &str,
    region: &str,
) -> Result<(), Failure> {
    let tx = db
        .transaction_with_behavior(TransactionBehavior::Immediate)
        .map_err(|_| internal())?;
    let existing: Option<String> = tx
        .query_row("SELECT region FROM buckets WHERE name=?", [name], |r| {
            r.get(0)
        })
        .optional()
        .map_err(|_| internal())?;
    store::create(existing.as_deref(), region)?;
    let count = tx
        .query_row("SELECT count(*) FROM buckets", [], |r| r.get(0))
        .map_err(|_| internal())?;
    store::bucket_capacity(count)?;
    let created = clock::timestamp(host).map_err(|_| internal())?;
    tx.execute(
        "INSERT INTO buckets VALUES(?,?,?)",
        [name, region, &created],
    )
    .map_err(|_| internal())?;
    tx.execute(
        "INSERT INTO aws_s3_config(bucket,status,public_access) VALUES(?,'',?)",
        [name, BLOCK_PUBLIC_ACCESS],
    )
    .map_err(|_| internal())?;
    tx.commit().map_err(|_| internal())
}

pub(super) fn delete(db: &mut Connection, name: &str) -> Result<(), Failure> {
    let tx = db
        .transaction_with_behavior(TransactionBehavior::Immediate)
        .map_err(|_| internal())?;
    let bucket = tx
        .query_row("SELECT 1 FROM buckets WHERE name=?", [name], |_| Ok(()))
        .optional()
        .map_err(|_| internal())?;
    store::bucket(bucket)?;
    let occupied = tx
        .query_row(
            "SELECT EXISTS(SELECT 1 FROM objects WHERE bucket=?1)
             OR EXISTS(SELECT 1 FROM aws_s3_versions WHERE bucket=?1)
             OR EXISTS(SELECT 1 FROM aws_s3_uploads WHERE bucket=?1)",
            [name],
            |r| r.get(0),
        )
        .map_err(|_| internal())?;
    buckets::empty(occupied)?;
    tx.execute("DELETE FROM buckets WHERE name=?", [name])
        .map_err(|_| internal())?;
    tx.commit().map_err(|_| internal())
}
