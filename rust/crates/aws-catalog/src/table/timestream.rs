//! Local Timestream Write management and bounded memory-store ingestion.
mod records;
use super::{Failure, Fault, Fields, Row, store};
use crate::raw::Raw;
pub(crate) use records::store as store_records;
pub use records::table_arn;
pub(super) use records::write;
use serde_json::Value;

pub(super) fn list_tables(input: &Fields) -> Result<(), Failure> {
    if !input.contains_key("DatabaseName") {
        return Err(Fault::invalid(
            "Specify DatabaseName: the simulator lists tables of one database at a time.",
        )
        .into());
    }
    Ok(())
}

pub(super) fn table_update(model: &str, spec: &Value) -> bool {
    model == "timestream-write"
        && spec["Name"] == "UpdateTable"
        && spec["Kind"] == "update"
        && spec["Resource"] == "table"
        && spec["Parent"] == "DatabaseName"
        && spec["Lookup"] == "TableName"
}

pub(super) fn writer(model: &str, spec: &Value) -> bool {
    model == "timestream-write"
        && spec["Kind"] == "native"
        && spec["Name"] == "WriteRecords"
        && spec["Handle"] == "timestream-write.WriteRecords.handle"
}

fn memory_window(row: &Row) -> store::Result<i64> {
    let hours = match row.document.get("RetentionProperties") {
        Some(Raw::Object(p)) => match p.get("MemoryStoreRetentionPeriodInHours") {
            Some(Raw::Number(h)) => h.parse::<i32>().ok(),
            _ => None,
        },
        _ => None,
    };
    match hours {
        Some(h @ 1..=8766) => Ok(i64::from(h) * 3_600_000_000_000),
        _ => Err(store::Error::Invalid(
            "invalid stored Timestream memory retention",
        )),
    }
}

/// Remove what has left the memory store. Gives the clock and the retention
/// of this table in nanoseconds.
pub fn prune(
    tx: &rusqlite::Transaction<'_>,
    row: &Row,
    clock: time::OffsetDateTime,
) -> store::Result<(i64, i64)> {
    let window = memory_window(row)?;
    let now = i64::try_from(clock.unix_timestamp_nanos())
        .map_err(|_| store::Error::Invalid("invalid Timestream clock"))?;
    let cutoff = now
        .checked_sub(window)
        .ok_or(store::Error::Invalid("invalid retention cutoff"))?;
    tx.execute(
        "DELETE FROM aws_timestream_records WHERE expires<=?1 OR (table_seq=?2 AND stamp<=?3)",
        (now, row.seq, cutoff),
    )?;
    Ok((now, window))
}

pub(super) fn update_retention(
    tx: &rusqlite::Transaction<'_>,
    row: &Row,
    clock: time::OffsetDateTime,
) -> store::Result<()> {
    let (_, window) = prune(tx, row, clock)?;
    tx.execute(
        "UPDATE aws_timestream_records SET expires=stamp+?1 WHERE table_seq=?2",
        (window, row.seq),
    )?;
    Ok(())
}

#[cfg(all(
    test,
    any(feature = "all-services", feature = "service-timestream-write")
))]
#[test]
fn supported_operations() {
    let service = crate::load("timestream-write").unwrap();
    assert!(super::change::requires_workflow(
        "timestream-write",
        "update",
        "table",
        "UpdateTable"
    ));
    for name in service.model().routes.keys() {
        assert_eq!(
            super::supported(&service, name),
            service.model().operations.contains_key(name) && name != "DescribeEndpoints",
            "{name}"
        );
    }
}
