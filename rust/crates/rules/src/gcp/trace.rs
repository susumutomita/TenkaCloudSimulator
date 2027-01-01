//! Cloud Trace v1 admission after wire decoding, before any observations are appended.

const MAX_BATCH: usize = 100;
const DAY_NS: i128 = 86_400_000_000_000;

pub struct Trace<'a> {
    pub project: &'a str,
    pub id: &'a str,
    pub spans: &'a [Span<'a>],
}

/// The adapter parses UTC nanoseconds but defers errors until their turn in Go's validation order.
#[derive(Clone, Copy)]
pub enum Timestamp {
    UnixNanos(i128),
    InvalidFormat,
    InvalidCalendar,
}

impl Timestamp {
    fn nanos(self) -> Result<i128, &'static str> {
        match self {
            Self::UnixNanos(value) => Ok(value),
            Self::InvalidFormat => {
                Err("An RFC 3339 timestamp with at most nanosecond precision is required.")
            }
            Self::InvalidCalendar => Err("An RFC 3339 timestamp is required."),
        }
    }
}

pub struct Span<'a> {
    pub id: &'a str,
    pub parent: &'a str,
    pub name: &'a str,
    pub kind: &'a str,
    pub labels: &'a [(&'a str, &'a str)],
    pub start: Timestamp,
    pub end: Timestamp,
}

pub fn valid_trace_id(id: &str) -> bool {
    id.len() == 32
        && id.bytes().any(|b| b != b'0')
        && id.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
}

fn valid_span_id(id: &str) -> bool {
    matches!(id.as_bytes().first(), Some(b'1'..=b'9')) && id.parse::<u64>().is_ok()
}

impl Span<'_> {
    pub fn is_root(&self) -> bool {
        matches!(self.parent, "" | "0")
    }

    fn validate(&self, now_ns: i128) -> Result<(), &'static str> {
        if !valid_span_id(self.id) || (!self.is_root() && !valid_span_id(self.parent)) {
            return Err("Use decimal strings for span IDs. The span ID must be nonzero.");
        }
        if !(1..128).contains(&self.name.len()) {
            return Err("The span name must contain between 1 and 127 bytes.");
        }
        if !matches!(
            self.kind,
            "" | "SPAN_KIND_UNSPECIFIED" | "RPC_CLIENT" | "RPC_SERVER"
        ) {
            return Err("Unknown v1 span kind.");
        }
        if self.labels.len() > 16 {
            return Err("The simulator accepts at most 16 labels per span.");
        }
        if self
            .labels
            .iter()
            .any(|(key, value)| !(1..128).contains(&key.len()) || value.len() > 1024)
        {
            return Err("The simulator accepts 1–127 byte label keys and values up to 1024 bytes.");
        }
        let start = self.start.nanos()?;
        let end = self.end.nanos()?;
        if end < start
            || start < now_ns.saturating_sub(14 * DAY_NS)
            || end > now_ns.saturating_add(3 * DAY_NS)
        {
            return Err("The span interval must be ordered and within the local ingestion window.");
        }
        Ok(())
    }
}

/// Repeated trace and span IDs count as distinct observations.
pub fn validate_batch(
    project: &str,
    traces: &[Trace<'_>],
    now_ns: i128,
) -> Result<(), &'static str> {
    if !(1..=MAX_BATCH).contains(&traces.len()) {
        return Err("Supply a nonempty array of traces within the local request limit.");
    }
    let mut count = 0;
    for trace in traces {
        if trace.project != project {
            return Err("A trace project must match the request project.");
        }
        if !valid_trace_id(trace.id) || trace.spans.is_empty() {
            return Err(
                "Each trace requires a nonzero 32-character lowercase hexadecimal ID and at least one span.",
            );
        }
        count += trace.spans.len();
        if count > MAX_BATCH {
            return Err("The simulator accepts at most 100 spans per request.");
        }
        for span in trace.spans {
            span.validate(now_ns)?;
        }
    }
    Ok(())
}
