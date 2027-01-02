//! Catalog writes retain the caller's transaction. Roll back the transaction
//! on any error, including a failed aggregate check after the final write.
use super::{COLUMNS, Error, Result, Row};
use crate::raw::{Fault, Raw, encode};
use rusqlite::{Connection, Transaction, params};

#[cfg(test)]
mod tests;

// Local storage budgets, not per-service AWS limits.
pub const MAX_DOCUMENT_BYTES: usize = 64 << 10;
pub const MAX_STORED_BYTES: i64 = 32 << 20;
pub const MAX_TAGS_PER_RESOURCE: usize = 50;
pub const DEFAULT_KIND_LIMIT: i64 = 100;

fn limit(message: &str) -> Error {
    Error::Fault(Fault {
        kind: "limit".into(),
        message: message.into(),
    })
}

pub fn encode_row(r: &Row) -> Result<(String, String)> {
    let document = encode(&Raw::Object(r.document.clone()))?;
    if document.len() > MAX_DOCUMENT_BYTES {
        return Err(limit(
            "The resource description exceeds the simulator's 64 KiB metadata limit.",
        ));
    }
    let tags = encode(&Raw::Object(
        r.tags
            .iter()
            .map(|(k, v)| (k.clone(), Raw::String(v.clone())))
            .collect(),
    ))?;
    Ok((
        String::from_utf8(document).expect("JSON is UTF-8"),
        String::from_utf8(tags).expect("JSON is UTF-8"),
    ))
}

/// SQLite's length on the two metadata columns counts TEXT characters.
/// Only prefix list descriptions are explicitly measured as BLOBs.
pub fn stored_bytes(db: &Connection) -> Result<i64> {
    Ok(db.query_row(
        "SELECT (SELECT COALESCE(sum(length(document) + length(tags)), 0) FROM aws_catalog_resources) +
         (SELECT COALESCE(sum(length(CAST(description AS BLOB)) + 200), 0) FROM aws_ec2_prefix_list_entries)",
        [],|row|row.get(0)
    )?)
}

pub fn next_seq(tx: &Transaction<'_>) -> Result<i64> {
    let next: i64 = tx.query_row(
        "SELECT next FROM aws_catalog_sequence WHERE id=1",
        [],
        |row| row.get(0),
    )?;
    let n = tx.execute(
        "UPDATE aws_catalog_sequence SET next=? WHERE id=1 AND next=?",
        params![next.wrapping_add(1), next],
    )?;
    if n != 1 {
        return Err(Error::Invalid(
            "catalog sequence did not advance exactly once",
        ));
    }
    Ok(next)
}

pub fn exactly_one(result: rusqlite::Result<usize>) -> Result<()> {
    match result {
        Ok(1) => Ok(()),
        Ok(_) => Err(Error::Stale),
        Err(e) if e.to_string().contains("UNIQUE") => Err(Error::Fault(Fault {
            kind: "conflict".into(),
            message: "A resource with this identity already exists.".into(),
        })),
        Err(e) => Err(e.into()),
    }
}

pub fn insert_row(tx: &Transaction<'_>, r: &Row) -> Result<()> {
    insert_unchecked(tx, r)?;
    within_budget(tx)
}

/// Batches can defer the full-table budget scan until all writes complete.
pub fn insert_unchecked(tx: &Transaction<'_>, r: &Row) -> Result<()> {
    let (document, tags) = encode_row(r)?;
    insert_encoded(tx, r, &document, &tags)
}

/// The stack adapter preserves the declared field order of its nested
/// placement structure on first insert, after encode_row checks its size.
pub(crate) fn insert_encoded(
    tx: &Transaction<'_>,
    r: &Row,
    document: &str,
    tags: &str,
) -> Result<()> {
    exactly_one(tx.execute(
        &format!("INSERT INTO aws_catalog_resources({COLUMNS}) VALUES(?,?,?,?,?,?,?,?,?,?,1)"),
        params![
            r.service, r.region, r.kind, r.parent, r.id, r.name, r.arn, document, tags, r.seq
        ],
    ))
}

pub fn within_budget(db: &Connection) -> Result<()> {
    if stored_bytes(db)? > MAX_STORED_BYTES {
        return Err(limit("The simulator catalog metadata budget is exhausted."));
    }
    Ok(())
}

pub fn update_row(tx: &Transaction<'_>, r: &Row) -> Result<()> {
    update_unchecked(tx, r)?;
    within_budget(tx)
}

/// Check both the identity of the creation and the revision authorized.
pub fn update_unchecked(tx: &Transaction<'_>, r: &Row) -> Result<()> {
    let (document, tags) = encode_row(r)?;
    exactly_one(tx.execute(
        "UPDATE aws_catalog_resources SET document=?, tags=?, generation=generation+1
         WHERE service=? AND arn=? AND seq=? AND generation=?",
        params![document, tags, r.service, r.arn, r.seq, r.generation],
    ))
}

pub fn rds_unprotected(r: &Row) -> Result<()> {
    if r.service != "rds" || r.document.get("DeletionProtection") != Some(&Raw::Bool(true)) {
        return Ok(());
    }
    let kind = match r.kind.as_str() {
        "dbInstance" => "DB Instance",
        "dbCluster" => "Cluster",
        _ => "",
    };
    Err(Error::Modeled(
        Fault {
            kind: "missing".into(),
            message: format!(
                "Cannot delete protected {kind}, please disable deletion protection and try again."
            ),
        },
        "InvalidParameterCombination",
    ))
}

pub fn delete_row(tx: &Transaction<'_>, r: &Row) -> Result<()> {
    rds_unprotected(r)?;
    exactly_one(tx.execute(
        "DELETE FROM aws_catalog_resources WHERE service=? AND arn=? AND seq=? AND generation=?",
        params![r.service, r.arn, r.seq, r.generation],
    ))
}

pub fn count_children(
    db: &Connection,
    service: &str,
    region: &str,
    parent: &str,
    kinds: &[&str],
) -> Result<i64> {
    let mut total = 0;
    for kind in kinds {
        total+=db.query_row(
            "SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=?",
            params![service,region,kind,parent],
            |row|row.get::<_,i64>(0)
        )?;
    }
    Ok(total)
}

pub fn delete_children(
    tx: &Transaction<'_>,
    service: &str,
    region: &str,
    parent: &str,
    kinds: &[&str],
) -> Result<()> {
    for kind in kinds {
        tx.execute(
            "DELETE FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=?",
            params![service,region,kind,parent],
        )?;
    }
    Ok(())
}
