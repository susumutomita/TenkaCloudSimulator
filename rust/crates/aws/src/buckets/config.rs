//! Bucket configuration inside the caller's IAM and storage transaction.
use super::{Failure, Input, Reply, attributes, internal, value, xml};
use rusqlite::{OptionalExtension, Transaction};
use tenka_sim_rules::{
    buckets::{
        config::{self as rules, Operation, Tag},
        versions,
    },
    store,
};

mod document;
mod saved;
#[cfg(test)]
mod tests;

fn exists(tx: &Transaction<'_>, bucket: &str) -> Result<(), Failure> {
    let row = tx
        .query_row("SELECT 1 FROM buckets WHERE name=?", [bucket], |_| Ok(()))
        .optional()
        .map_err(|_| internal())?;
    Ok(store::bucket(row)?)
}

fn read_tags(tx: &Transaction<'_>, bucket: &str) -> Result<Reply, Failure> {
    let sql = "SELECT t.document FROM buckets b LEFT JOIN aws_s3_tags t ON b.name=t.bucket WHERE b.name=?";
    let row: Option<Option<String>> = tx
        .query_row(sql, [bucket], |r| r.get(0))
        .optional()
        .map_err(|_| internal())?;
    let raw = store::bucket(row)?
        .ok_or_else(|| Failure::new("NoSuchTagSet", "The bucket has no tag set."))?;
    Ok(document::tagging(saved::decode(&raw)?))
}

pub(crate) fn write_tags(
    tx: &Transaction<'_>,
    bucket: &str,
    mut tags: Vec<Tag>,
) -> Result<(), Failure> {
    rules::validate(&tags)?;
    exists(tx, bucket)?;
    if tags.is_empty() {
        tx.execute("DELETE FROM aws_s3_tags WHERE bucket=?", [bucket])
            .map_err(|_| internal())?;
    } else {
        tags.sort_unstable_by(|a, b| a.key.cmp(&b.key));
        let document = crate::parameters::wire::encode(&tags);
        let sql = "INSERT INTO aws_s3_tags(bucket,document) VALUES(?,?)
            ON CONFLICT(bucket) DO UPDATE SET document=excluded.document";
        tx.execute(sql, [bucket, &document])
            .map_err(|_| internal())?;
    }
    Ok(())
}

fn read_class(tx: &Transaction<'_>, bucket: &str) -> Result<Reply, Failure> {
    exists(tx, bucket)?;
    let class: Option<String> = tx
        .query_row(
            "SELECT default_storage_class FROM aws_s3_config WHERE bucket=?",
            [bucket],
            |r| r.get(0),
        )
        .optional()
        .map_err(|_| internal())?;
    let class = versions::class("", class.as_deref().unwrap_or("STANDARD"))?;
    Ok(document::configuration(class))
}

pub(super) fn handle(
    tx: &Transaction<'_>,
    name: &str,
    request: &Input,
    params: &[(String, String)],
) -> Result<Reply, Failure> {
    let op = rules::operation(name, request.method().as_str(), params)?;
    let body = request.body();
    if matches!(op, Operation::PutClass | Operation::PutTags) {
        op.size(body.len())?;
        attributes::checksums(request.headers(), body)?;
        op.require_checksum(|key| value(request.headers(), key))?;
    }
    match op {
        Operation::GetClass => read_class(tx, name),
        Operation::GetTags => read_tags(tx, name),
        Operation::DeleteTags => {
            write_tags(tx, name, Vec::new())?;
            Ok(http::Response::builder()
                .status(204)
                .body(Vec::new())
                .unwrap())
        }
        Operation::PutTags => {
            write_tags(tx, name, document::tags(body)?)?;
            Ok(Reply::new(Vec::new()))
        }
        Operation::PutClass => {
            let class = document::class(body)?;
            exists(tx, name)?;
            // Only future writes without an explicit class inherit the new value.
            let sql="INSERT INTO aws_s3_config(bucket,status,default_storage_class) VALUES(?,'',?)
                ON CONFLICT(bucket) DO UPDATE SET default_storage_class=excluded.default_storage_class";
            tx.execute(sql, [name, class]).map_err(|_| internal())?;
            Ok(Reply::new(Vec::new()))
        }
    }
}
