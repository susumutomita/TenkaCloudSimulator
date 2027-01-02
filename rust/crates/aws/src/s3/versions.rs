//! Native S3 object history and its shared current-object view. The caller
//! commits the request transaction only after all operations have succeeded.
use super::{Failure, Host, attributes, internal};
use crate::cfn::custom_s3;
use rusqlite::{OptionalExtension, Transaction, params, types::ValueRef};
use tenka_sim_core::{clock, id};
use tenka_sim_rules::{
    buckets::versions::{self as rules, Delete, Mode},
    store,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

#[cfg(test)]
mod tests;

#[derive(Default)]
pub struct Write<'a> {
    /// Go stores opaque HTTP field bytes as SQLite TEXT, including non-UTF-8.
    pub content_type: &'a [u8],
    pub etag: &'a str,
    pub class: &'a str,
    pub if_match: &'a str,
    pub if_none: &'a str,
    pub attributes: &'a str,
    pub data: &'a [u8],
}

#[derive(Default, Debug, PartialEq, Eq)]
pub struct Version {
    pub id: String,
    pub content_type: Vec<u8>,
    pub etag: String,
    pub class: String,
    pub modified: String,
    pub attributes: String,
    pub marker: bool,
    pub data: Vec<u8>,
}

pub(crate) fn mode(tx: &Transaction<'_>, bucket: &str) -> Result<Mode, Failure> {
    let sql = "SELECT coalesce(c.status,'') FROM buckets b
        LEFT JOIN aws_s3_config c ON c.bucket=b.name WHERE b.name=?";
    let status: Option<String> = tx
        .query_row(sql, [bucket], |r| r.get(0))
        .optional()
        .map_err(|_| internal())?;
    Ok(Mode::from_status(&store::bucket(status)?))
}

pub(crate) fn import(tx: &Transaction<'_>, bucket: &str, key: &str) -> Result<(), Failure> {
    let expected = tx
        .query_row(
            "SELECT count(*) FROM objects o WHERE bucket=? AND key=? AND NOT EXISTS
    (SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key)",
            [bucket, key],
            |r| r.get(0),
        )
        .map_err(|_| internal())?;
    let sql = "INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data)
        SELECT bucket,key,'null',0,content_type,etag,modified,data FROM objects o WHERE bucket=? AND key=?
        AND NOT EXISTS
        (SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key)";
    let actual = tx.execute(sql, [bucket, key]).map_err(|_| internal())?;
    rules::imported(expected, actual)
}

fn modified(raw: &str) -> Result<String, Failure> {
    OffsetDateTime::parse(raw, &Rfc3339)
        .map_err(|_| internal())?
        .format(&Rfc3339)
        .map_err(|_| internal())
}

fn read(
    tx: &Transaction<'_>,
    bucket: &str,
    key: &str,
    id: &str,
) -> Result<Option<Version>, Failure> {
    let sql = "SELECT version,marker,content_type,etag,modified,data,
        storage_class,attributes
        FROM aws_s3_versions WHERE bucket=?1 AND key=?2 AND (?3='' OR version=?3) ORDER BY seq DESC LIMIT 1";
    let mut found = tx
        .query_row(sql, [bucket, key, id], |r| {
            Ok(Version {
                id: r.get(0)?,
                marker: r.get(1)?,
                content_type: r.get_ref(2)?.as_bytes()?.to_vec(),
                etag: r.get(3)?,
                modified: r.get(4)?,
                data: r.get(5)?,
                class: r.get(6)?,
                attributes: r.get(7)?,
            })
        })
        .optional()
        .map_err(|_| internal())?;
    if let Some(v) = &mut found {
        attributes::check_saved(&v.attributes)?;
        v.modified = modified(&v.modified)?;
    }
    Ok(found)
}

pub fn get(tx: &Transaction<'_>, bucket: &str, key: &str, id: &str) -> Result<Version, Failure> {
    let mode = mode(tx, bucket)?;
    import(tx, bucket, key)?;
    let mut v = read(tx, bucket, key, id)?.ok_or_else(|| rules::missing(id))?;
    v.id = mode.visible_id(id, &v.id).into();
    Ok(v)
}

fn clear(tx: &Transaction<'_>, bucket: &str, key: &str) -> Result<(), Failure> {
    tx.execute(
        "DELETE FROM objects WHERE bucket=? AND key=?",
        [bucket, key],
    )
    .map_err(|_| internal())?;
    Ok(())
}

fn refresh(tx: &Transaction<'_>, bucket: &str, key: &str) -> Result<(), Failure> {
    let Some(v) = read(tx, bucket, key, "")?.filter(|v| !v.marker) else {
        return clear(tx, bucket, key);
    };
    let sql = "INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES(?,?,?,?,?,?)
        ON CONFLICT(bucket,key) DO UPDATE SET
        content_type=excluded.content_type,etag=excluded.etag,modified=excluded.modified,data=excluded.data";
    let n = tx
        .execute(
            sql,
            params![
                bucket,
                key,
                ValueRef::Text(&v.content_type),
                v.etag,
                v.modified,
                v.data
            ],
        )
        .map_err(|_| internal())?;
    rules::written(n)
}

fn allocate(
    tx: &Transaction<'_>,
    host: &dyn Host,
    bucket: &str,
    key: &str,
    mode: Mode,
    object: Option<usize>,
) -> Result<String, Failure> {
    let id = if mode == Mode::Enabled {
        id::random_hex::<16>(host).map_err(|_| internal())?
    } else {
        tx.execute(
            "DELETE FROM aws_s3_versions WHERE bucket=? AND key=? AND version='null'",
            [bucket, key],
        )
        .map_err(|_| internal())?;
        // A stale current row would count as an untouched legacy object.
        clear(tx, bucket, key)?;
        "null".into()
    };
    quota(tx, object)?;
    Ok(id)
}

pub(super) fn quota(tx: &Transaction<'_>, object: Option<usize>) -> Result<(), Failure> {
    let sql = "SELECT
        (SELECT coalesce(sum(length(data)),0) FROM aws_s3_parts)
        +(SELECT coalesce(sum(length(data)),0) FROM aws_s3_versions)
        +(SELECT coalesce(sum(length(data)),0) FROM objects o WHERE NOT EXISTS(SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key)),
        (SELECT count(*) FROM aws_s3_parts)+(SELECT count(*) FROM aws_s3_versions)
        +(SELECT count(*) FROM objects o WHERE NOT EXISTS(SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key))";
    let (stored, count) = tx
        .query_row(sql, [], |r| Ok((r.get(0)?, r.get(1)?)))
        .map_err(|_| internal())?;
    rules::quota(stored, count, object)
}

pub(super) fn storage_class(
    tx: &Transaction<'_>,
    bucket: &str,
    explicit: &str,
) -> Result<String, Failure> {
    let default: Option<String> = if explicit.is_empty() {
        tx.query_row(
            "SELECT default_storage_class FROM aws_s3_config WHERE bucket=?",
            [bucket],
            |r| r.get(0),
        )
        .optional()
        .map_err(|_| internal())?
    } else {
        None
    };
    Ok(rules::class(explicit, default.as_deref().unwrap_or("STANDARD"))?.into())
}

pub fn put(
    tx: &Transaction<'_>,
    host: &dyn Host,
    bucket: &str,
    key: &str,
    write: Write<'_>,
) -> Result<Version, Failure> {
    put_request(tx, host, bucket, key, write, None)
}

// The bridge attaches this extension to direct SDK calls only. S3 copies,
// multipart completion, and ordinary object writes do not acquire claims.
pub(super) fn put_request(
    tx: &Transaction<'_>,
    host: &dyn Host,
    bucket: &str,
    key: &str,
    write: Write<'_>,
    request: Option<&custom_s3::Request>,
) -> Result<Version, Failure> {
    rules::size(write.content_type.len(), write.data.len())?;
    let writer = custom_s3::writer(tx, host, request, bucket, key, "", false)?;
    let mode = mode(tx, bucket)?;
    let class = storage_class(tx, bucket, write.class)?;
    import(tx, bucket, key)?;
    let old = read(tx, bucket, key, "")?
        .filter(|v| !v.marker)
        .map(|v| v.etag);
    store::preconditions(old.as_deref(), write.if_match, write.if_none)?;
    let id = allocate(tx, host, bucket, key, mode, Some(write.data.len()))?;
    let modified = clock::timestamp(host).map_err(|_| internal())?;
    let sql =
        "INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data,
        storage_class,attributes)
        VALUES(?,?,?,0,?,?,?,?,?,?)";
    let n = tx
        .execute(
            sql,
            params![
                bucket,
                key,
                id,
                ValueRef::Text(write.content_type),
                write.etag,
                modified,
                write.data,
                class,
                write.attributes
            ],
        )
        .map_err(|_| internal())?;
    rules::written(n)?;
    refresh(tx, bucket, key)?;
    let version = Version {
        id: mode.visible_id("", &id).into(),
        content_type: write.content_type.into(),
        etag: write.etag.into(),
        class,
        modified,
        attributes: write.attributes.into(),
        data: write.data.to_vec(),
        marker: false,
    };
    custom_s3::claim(tx, writer, bucket, key, &version)?;
    Ok(version)
}

pub fn delete(
    tx: &Transaction<'_>,
    host: &dyn Host,
    bucket: &str,
    key: &str,
    id: &str,
) -> Result<Version, Failure> {
    delete_request(tx, host, bucket, key, id, None)
}

// The caller owns the transaction, or the current per-key savepoint for
// DeleteObjects. A named delete may return a marker it just removed.
pub(super) fn delete_request(
    tx: &Transaction<'_>,
    host: &dyn Host,
    bucket: &str,
    key: &str,
    id: &str,
    request: Option<&custom_s3::Request>,
) -> Result<Version, Failure> {
    let mode = mode(tx, bucket)?;
    let writer = custom_s3::writer(tx, host, request, bucket, key, id, true)?;
    import(tx, bucket, key)?;
    let mut v = Version {
        id: id.into(),
        ..Version::default()
    };
    match mode.delete(id) {
        Delete::Named => {
            // Go validates only the timestamp when removing a specific row.
            let sql = "SELECT marker,modified,seq=
                (SELECT max(seq) FROM aws_s3_versions WHERE bucket=?1 AND key=?2)
                FROM aws_s3_versions WHERE bucket=?1 AND key=?2 AND version=?3";
            let row: Option<(bool, String, bool)> = tx
                .query_row(sql, [bucket, key, id], |r| {
                    Ok((r.get(0)?, r.get(1)?, r.get(2)?))
                })
                .optional()
                .map_err(|_| internal())?;
            let Some((marker, time, latest)) = row else {
                return Ok(v);
            };
            modified(&time)?;
            v.marker = marker;
            tx.execute(
                "DELETE FROM aws_s3_versions WHERE bucket=? AND key=? AND version=?",
                [bucket, key, id],
            )
            .map_err(|_| internal())?;
            if !latest {
                return Ok(v);
            }
        }
        Delete::Purge => {
            tx.execute(
                "DELETE FROM aws_s3_versions WHERE bucket=? AND key=?",
                [bucket, key],
            )
            .map_err(|_| internal())?;
        }
        Delete::Marker => {
            v.marker = true;
            v.id = allocate(tx, host, bucket, key, mode, None)?;
            let modified = clock::timestamp(host).map_err(|_| internal())?;
            let sql = "INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data)
                VALUES(?,?,?,1,'','',?,X'')";
            tx.execute(sql, [bucket, key, &v.id, &modified])
                .map_err(|_| internal())?;
        }
    }
    refresh(tx, bucket, key)?;
    if id.is_empty() && v.marker {
        custom_s3::claim(tx, writer, bucket, key, &v)?;
    }
    Ok(v)
}
