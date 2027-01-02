//! Wall-clock timestamps for persisted objects. Use Host::elapsed for
//! monotonic deadlines, never a persisted wall-clock value.
use crate::Host;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

/// UTC in the same format as Go's time.RFC3339Nano, including omitted
/// fractional seconds when the timestamp falls on a whole second.
pub fn timestamp(host: &dyn Host) -> Result<String, time::Error> {
    let now = OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos())?;
    Ok(now.format(&Rfc3339)?)
}
