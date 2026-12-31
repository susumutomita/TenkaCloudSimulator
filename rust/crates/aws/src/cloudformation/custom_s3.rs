//! Ownership of native S3 versions written by a custom resource. Call after
//! IAM, inside the same transaction as the write (or the same batch savepoint).
//! Stack creation and removal own the bucket generation binding in s3.rs.
use crate::buckets::versions::{self, Version};
use rusqlite::{OptionalExtension, Transaction, params};
use tenka_sim_core::Host;
use tenka_sim_rules::buckets::{Failure, versions::Mode};

#[cfg(test)]
mod tests;

/// Only the host of a direct custom-resource invocation supplies this context.
/// It is never parsed from SDK input or copied to a nested function.
#[derive(Clone, Debug)]
pub(crate) struct Request {
    pub stack_id: String,
    pub logical_id: String,
    pub request_id: String,
    pub invocation_id: String,
    pub request_type: String,
}

fn internal(_: rusqlite::Error) -> Failure {
    Failure::new("InternalError", "Simulator S3 state operation failed.")
}

fn pending(tx: &Transaction<'_>, host: &dyn Host, request: &Request) -> Result<(), Failure> {
    let sql = "SELECT deadline FROM aws_cfn_custom_callbacks
        WHERE stack_id=? AND logical_id=? AND request_id=? AND invocation_id=?
        AND request_type=? AND state='PENDING'";
    let deadline: Option<i64> = tx
        .query_row(
            sql,
            params![
                request.stack_id,
                request.logical_id,
                request.request_id,
                request.invocation_id,
                request.request_type
            ],
            |r| r.get(0),
        )
        .optional()
        .map_err(internal)?;
    if !deadline.is_some_and(|deadline| i128::from(deadline) > host.unix_nanos()) {
        return Err(Failure::new(
            "AccessDenied",
            "The custom resource request is no longer pending.",
        ));
    }
    Ok(())
}

fn bound(tx: &Transaction<'_>, stack: &str, bucket: &str) -> Result<bool, Failure> {
    let sql = "SELECT EXISTS(SELECT 1 FROM aws_s3_bucket_generations g
        JOIN aws_cfn_ownership o ON o.physical_id=g.bucket AND o.namespace='' AND o.kind='AWS::S3::Bucket'
        WHERE g.bucket=b.bucket AND g.generation=b.generation AND o.stack_id=b.stack_id)
        FROM aws_cfn_custom_buckets b WHERE b.stack_id=? AND b.bucket=?";
    match tx
        .query_row(sql, (stack, bucket), |row| row.get(0))
        .optional()
        .map_err(internal)?
    {
        None => Ok(false), // External bucket or an older stack with no binding.
        Some(true) => Ok(true),
        Some(false) => Err(Failure::new(
            "AccessDenied",
            "The stack no longer owns this bucket generation.",
        )),
    }
}

/// Return the claim to record for an immutable version, a replacement, or
/// an unqualified delete marker. A missing binding never acquires one here.
pub(crate) fn writer<'a>(
    tx: &Transaction<'_>,
    host: &dyn Host,
    request: Option<&'a Request>,
    bucket: &str,
    key: &str,
    version: &str,
    deleting: bool,
) -> Result<Option<&'a Request>, Failure> {
    let Some(request) = request else {
        return Ok(None);
    };
    pending(tx, host, request)?;
    if !bound(tx, &request.stack_id, bucket)? {
        return Ok(None);
    }
    let mode = versions::mode(tx, bucket)?;
    if !deleting && mode == Mode::Enabled
        || deleting && mode == Mode::Unversioned && version.is_empty()
    {
        return Ok(Some(request));
    }
    versions::import(tx, bucket, key)?;
    // In suspended mode an unqualified delete affects both the newest
    // version and a potentially older null version. Check both owners.
    let latest = deleting && version.is_empty();
    let version = if version.is_empty() && mode != Mode::Enabled {
        "null"
    } else {
        version
    };
    // Unversioned PUTs can hand off a key between resources of one stack.
    let allow_stack_put = !deleting && mode == Mode::Unversioned;
    let sql = "SELECT EXISTS(SELECT 1 FROM aws_s3_versions v
        LEFT JOIN aws_cfn_custom_versions c ON c.seq=v.seq
        WHERE v.bucket=? AND v.key=?
        AND (v.version=? OR (? AND v.seq=(SELECT max(seq) FROM aws_s3_versions WHERE bucket=v.bucket AND key=v.key)))
        AND (c.stack_id IS NULL OR c.stack_id<>? OR (NOT ? AND c.logical_id<>?)))";
    let foreign: bool = tx
        .query_row(
            sql,
            params![
                bucket,
                key,
                version,
                latest,
                request.stack_id,
                allow_stack_put,
                request.logical_id
            ],
            |row| row.get(0),
        )
        .map_err(internal)?;
    if foreign {
        return Err(Failure::new(
            "AccessDenied",
            "The custom resource does not own this object version.",
        ));
    }
    Ok(Some(request))
}

/// Called after a successful PUT or creation of a delete marker. Removing
/// an explicit version merely drops its existing claim via ON DELETE CASCADE.
pub(crate) fn claim(
    tx: &Transaction<'_>,
    writer: Option<&Request>,
    bucket: &str,
    key: &str,
    version: &Version,
) -> Result<(), Failure> {
    let Some(writer) = writer else { return Ok(()) };
    let id = if version.id.is_empty() {
        "null"
    } else {
        &version.id
    };
    let sql = "INSERT INTO aws_cfn_custom_versions(seq,stack_id,logical_id,request_id)
        SELECT seq,?,?,? FROM aws_s3_versions WHERE bucket=? AND key=? AND version=? AND marker=?";
    let rows = tx
        .execute(
            sql,
            params![
                writer.stack_id,
                writer.logical_id,
                writer.request_id,
                bucket,
                key,
                id,
                version.marker
            ],
        )
        .map_err(internal)?;
    if rows != 1 {
        return Err(Failure::new(
            "InternalError",
            "Simulator S3 state operation failed.",
        ));
    }
    Ok(())
}

/// Called by the orchestrator only after the matching Delete succeeded.
/// A retry cannot confirm markers left by an earlier failed attempt.
#[cfg(any(test, all(feature = "python", not(target_family = "wasm"))))]
pub(crate) fn confirm_delete(tx: &Transaction<'_>, request: &Request) -> super::Result<()> {
    tx.execute(
        "UPDATE aws_cfn_custom_versions SET confirmed=1
        WHERE stack_id=? AND logical_id=? AND request_id=?",
        params![request.stack_id, request.logical_id, request.request_id],
    )?;
    Ok(())
}
