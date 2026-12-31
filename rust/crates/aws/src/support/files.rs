//! Temporary attachment sets expire independently of copies in submitted communications.
use super::*;
use base64::{Engine, engine::general_purpose::STANDARD};
#[derive(Deserialize, serde::Serialize)]
#[serde(deny_unknown_fields, rename_all = "camelCase")]
pub(super) struct File {
    file_name: String,
    data: String,
}

fn expiry(tx: &Transaction<'_>, id: &str, now: i64) -> Result<i64> {
    let until = tx
        .query_row(
            "SELECT expires_us FROM aws_support_attachment_sets WHERE set_id=?",
            [id],
            |r| r.get(0),
        )
        .optional()?;
    rules::expiry(until, now).map_err(Into::into)
}
fn reserve(tx: &Transaction<'_>, files: &[(String, Vec<u8>)]) -> Result<()> {
    let used = tx.query_row(
        "SELECT (SELECT COALESCE(SUM(length(data)),0) FROM aws_support_staged_files) +
         (SELECT COALESCE(SUM(length(data)),0) FROM aws_support_attachments)",
        [],
        |r| r.get(0),
    )?;
    rules::file_capacity(used, files.iter().map(|(_, data)| data.len() as i64).sum())
        .map_err(Into::into)
}

pub(super) fn stage(
    tx: &Transaction<'_>,
    input: Input,
    now: OffsetDateTime,
    random: Random<'_>,
) -> Result<Value> {
    if input.attachments.is_empty() {
        return Err(Error::Invalid);
    }
    let mut files = Vec::new();
    for file in input.attachments {
        let bytes = STANDARD.decode(file.data).map_err(|_| Error::Invalid)?;
        rules::file(&file.file_name, bytes.len())?;
        files.push((file.file_name, bytes));
    }
    let mut id = input.attachment_set_id;
    let until = if id.is_empty() {
        let active: i64 = tx.query_row(
            "SELECT COUNT(*) FROM aws_support_attachment_sets WHERE expires_us>?",
            [micros(now)],
            |r| r.get(0),
        )?;
        rules::set_capacity(active)?;
        id = format!("set-{}", random()?);
        let until = micros(now + Duration::hours(1));
        one(
            tx,
            "INSERT INTO aws_support_attachment_sets VALUES(?,?)",
            params![id, until],
        )?;
        until
    } else {
        expiry(tx, &id, micros(now))?
    };
    let count: i64 = tx.query_row(
        "SELECT COUNT(*) FROM aws_support_staged_files WHERE set_id=?",
        [&id],
        |r| r.get(0),
    )?;
    rules::append_files(count, files.len())?;
    reserve(tx, &files)?;
    for (i, (name, data)) in files.iter().enumerate() {
        one(
            tx,
            "INSERT INTO aws_support_staged_files VALUES(?,?,?,?)",
            params![id, count + i as i64, name, data],
        )?;
    }
    Ok(json!({"attachmentSetId":id,"expiryTime":timestamp(until)?}))
}
pub(super) fn submit(
    tx: &Transaction<'_>,
    set: &str,
    seq: i64,
    now: i64,
    random: Random<'_>,
) -> Result<()> {
    expiry(tx, set, now)?;
    let mut query = tx.prepare(
        "SELECT name,data FROM aws_support_staged_files WHERE set_id=? ORDER BY position LIMIT 4",
    )?;
    let files = query
        .query_map([set], |r| Ok((r.get(0)?, r.get(1)?)))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    if !(1..=3).contains(&files.len()) {
        return Err(Error::Internal);
    }
    reserve(tx, &files)?;
    for (i, (name, data)) in files.into_iter().enumerate() {
        let id = format!("attachment-{}", random()?);
        one(
            tx,
            "INSERT INTO aws_support_attachments VALUES(?,?,?,?,?)",
            params![id, seq, i as i64, name, data],
        )?;
        let stored: (String, Vec<u8>) = tx.query_row(
            "SELECT name,data FROM aws_support_attachments
             WHERE attachment_id=? AND sequence=? AND position=?",
            params![id, seq, i as i64],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        if stored != (name, data) {
            return Err(Error::Internal);
        }
    }
    Ok(())
}
pub(super) fn describe(tx: &Transaction<'_>, id: &str, cutoff: i64) -> Result<Value> {
    if id.is_empty() {
        return Err(Error::Invalid);
    }
    let (name, data): (String, Vec<u8>) = tx
        .query_row(
            "SELECT a.name,a.data FROM aws_support_attachments a
 JOIN aws_support_communications m ON m.sequence=a.sequence
 JOIN aws_support_cases c ON c.case_id=m.case_id
 WHERE a.attachment_id=? AND c.created_us>=?",
            params![id, cutoff],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?
        .ok_or(Error::AttachmentIdNotFound)?;
    Ok(json!({"attachment":{"fileName":name,"data":STANDARD.encode(data)}}))
}
