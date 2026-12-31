//! Local stream metadata only. The creation clock and row commit together.
use crate::{
    dispatch::Fields,
    raw::{Fault, Raw},
    store::{self, Row},
    value::{Canonical, Failure},
};
use rusqlite::{Connection, Transaction};
use serde_json::Value;
use time::OffsetDateTime;

fn invalid(message: &str) -> Failure {
    Failure {
        fields: Fields::new(),
        fault: Fault::invalid(message),
        code: Some("InvalidArgumentException".into()),
    }
}

fn hours(fields: &Fields, key: &str) -> Option<i64> {
    match fields.get(key)? {
        Raw::Number(n) => n.parse().ok(),
        _ => None,
    }
}

pub(crate) fn stream(fields: &Fields) -> Result<(), Failure> {
    if fields.contains_key("DataRetentionInHours")
        && !hours(fields, "DataRetentionInHours").is_some_and(|h| (0..=87600).contains(&h))
    {
        return Err(invalid("DataRetentionInHours must be from 0 to 87600."));
    }
    if fields.contains_key("StreamStorageConfiguration") {
        return Err(invalid(
            "StreamStorageConfiguration is not supported by the simulator.",
        ));
    }
    Ok(())
}

pub(crate) fn selector(fields: &Fields) -> Result<(), Failure> {
    if !["StreamName", "StreamARN"]
        .iter()
        .any(|k| matches!(fields.get(*k),Some(Raw::String(s)) if !s.is_empty()))
    {
        return Err(invalid("StreamName or StreamARN is required."));
    }
    Ok(())
}

pub(crate) fn retention_spec(model: &str, spec: &Value) -> bool {
    model == "kinesisvideo"
        && spec["Name"] == "UpdateDataRetention"
        && spec["Resource"] == "stream"
        && spec["Kind"] == "update"
        && spec["Token"] == "CurrentVersion"
        && spec["Edit"] == true
        && spec["Check"] == "kinesisvideo.UpdateDataRetention.check"
        && spec["Merged"] == "kinesisvideo.UpdateDataRetention.merged"
}

pub(crate) fn retention(doc: &mut Fields, fields: &Fields) -> Result<(), Failure> {
    let bad = || invalid("The data retention period must stay from 0 to 87600 hours.");
    let current = hours(doc, "DataRetentionInHours").ok_or_else(bad)?;
    let delta = hours(fields, "DataRetentionChangeInHours")
        .filter(|v| *v >= 0)
        .ok_or_else(bad)?;
    let next = match fields.get("Operation") {
        Some(Raw::String(op)) if op == "INCREASE_DATA_RETENTION" => current.checked_add(delta),
        Some(Raw::String(op)) if op == "DECREASE_DATA_RETENTION" => current.checked_sub(delta),
        _ => None,
    }
    .filter(|v| (0..=87600).contains(v))
    .ok_or_else(bad)?;
    doc.insert("DataRetentionInHours".into(), Raw::Number(next.to_string()));
    Ok(())
}

// Select the exact ARN before target authorization. A racing creator forces
// a new candidate and another authorization, never reuse of an older ARN.
pub(crate) fn candidate(db: &Connection, row: &mut Row, now: OffsetDateTime) -> store::Result<i64> {
    let exists: bool = db.query_row(
        "SELECT EXISTS(SELECT 1 FROM sqlite_schema
            WHERE type='table' AND name='aws_kinesisvideo_creation_clock')",
        [],
        |r| r.get(0),
    )?;
    let previous: i64 = if exists {
        db.query_row(
            "SELECT last_ms FROM aws_kinesisvideo_creation_clock WHERE singleton=1",
            [],
            |r| r.get(0),
        )?
    } else {
        1
    };
    let bad = || store::Error::Invalid("invalid Kinesis creation clock");
    let next = previous.checked_add(1).filter(|n| *n > 1).ok_or_else(bad)?;
    let ms = next.max(i64::try_from(now.unix_timestamp_nanos() / 1_000_000).map_err(|_| bad())?);
    let time =
        OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000).map_err(|_| bad())?;
    let prefix = row.arn.strip_suffix("/*").ok_or_else(bad)?;
    row.arn = format!("{prefix}/{ms}");
    row.document
        .insert("StreamARN".into(), Raw::String(row.arn.clone()));
    row.document
        .insert("CreationTime".into(), Canonical::Timestamp(time).stored()?);
    if matches!(row.document.get("KmsKeyId"), Some(Raw::String(id)) if id == "alias/aws/kinesisvideo")
    {
        row.document
            .insert("Status".into(), Raw::String("ACTIVE".into()));
    }
    Ok(ms)
}

pub(crate) fn claim(tx: &Transaction<'_>, ms: i64) -> store::Result<bool> {
    tx.execute_batch(
        "CREATE TABLE IF NOT EXISTS aws_kinesisvideo_creation_clock (
        singleton INTEGER PRIMARY KEY CHECK(singleton=1), last_ms INTEGER NOT NULL
    );",
    )?;
    Ok(tx.execute(
        "INSERT INTO aws_kinesisvideo_creation_clock(singleton,last_ms) VALUES(1,?1)
        ON CONFLICT(singleton) DO UPDATE SET last_ms=excluded.last_ms
        WHERE last_ms>=1 AND last_ms<excluded.last_ms",
        [ms],
    )? == 1)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn stream_clock_advances_across_commits_at_the_same_time() {
        let mut db = Connection::open_in_memory().unwrap();
        let now = OffsetDateTime::from_unix_timestamp(12).unwrap();
        for expected in [12000, 12001] {
            let mut row = Row {
                arn: "arn:aws:kinesisvideo:us-east-1:000000000000:stream/demo/*".into(),
                ..Row::default()
            };
            let ms = candidate(&db, &mut row, now).unwrap();
            assert_eq!(ms, expected);
            assert!(row.arn.ends_with(&format!("/{ms}")));
            let tx = db.transaction().unwrap();
            assert!(claim(&tx, ms).unwrap());
            tx.commit().unwrap();
        }
    }
}
