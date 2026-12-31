//! ResolveCase, including the same calendar retention sweep as other mutations.
use rusqlite::{Connection, OptionalExtension};
use serde_json::{Value, json};
use time::{Date, Duration, OffsetDateTime};
#[derive(Debug, PartialEq)]
pub enum Error {
    AccessDeniedException,
    Invalid,
    CaseIdNotFound,
    Internal,
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::Internal
    }
}
fn micros(t: OffsetDateTime) -> i64 {
    t.unix_timestamp_nanos().div_euclid(1000) as i64
}
pub fn resolve_case(
    db: &mut Connection,
    author: &str,
    id: &str,
    now: OffsetDateTime,
    allowed: impl FnOnce(&str, &str) -> bool,
) -> Result<Value, Error> {
    if author.is_empty() || !allowed("support:ResolveCase", "*") {
        return Err(Error::AccessDeniedException);
    }
    let tx = db.transaction()?;
    let now = now.to_offset(time::UtcOffset::UTC);
    // Go AddDate normalizes leap day to March 1 in non-leap years.
    let first =
        Date::from_calendar_date(now.year() - 1, now.month(), 1).map_err(|_| Error::Internal)?;
    let cutoff = micros(now.replace_date(first + Duration::days(i64::from(now.day() - 1))));
    tx.execute(
        "DELETE FROM aws_support_cases WHERE created_us < ?",
        [cutoff],
    )?;
    tx.execute("DELETE FROM aws_support_staged_files WHERE set_id IN (SELECT set_id FROM aws_support_attachment_sets WHERE expires_us <= ?)",[micros(now)])?;
    tx.execute(
        "DELETE FROM aws_support_attachment_sets WHERE expires_us < ?",
        [micros(now - Duration::days(1))],
    )?;
    if id.is_empty() {
        return Err(Error::Invalid);
    }
    let status: String = tx
        .query_row(
            "SELECT status FROM aws_support_cases WHERE case_id=? AND created_us>=?",
            rusqlite::params![id, cutoff],
            |r| r.get(0),
        )
        .optional()?
        .ok_or(Error::CaseIdNotFound)?;
    if status != "resolved" {
        let before = tx.total_changes();
        if tx.execute(
            "UPDATE aws_support_cases SET status='resolved' WHERE case_id=? AND status=?",
            [id, &status],
        )? != 1
            || tx.total_changes() - before != 1
        {
            return Err(Error::Internal);
        }
        let saved: String = tx.query_row(
            "SELECT status FROM aws_support_cases WHERE case_id=? AND created_us>=0",
            [id],
            |r| r.get(0),
        )?;
        if saved != "resolved" {
            return Err(Error::Internal);
        }
    }
    tx.commit()?;
    Ok(json!({"initialCaseStatus":status,"finalCaseStatus":"resolved"}))
}
