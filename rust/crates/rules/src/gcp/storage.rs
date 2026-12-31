//! Cloud Storage media reads, after project authorization and generation
//! selection. Derive the slice from the same immutable version as the ETag.
#[derive(Debug, PartialEq, Eq)]
pub enum Media<'a> {
    Full(&'a [u8]),
    Partial { first: usize, bytes: &'a [u8] },
}

#[derive(Debug, PartialEq, Eq)]
pub enum Refusal {
    Invalid,
    RequestedRangeNotSatisfiable,
    ConditionNotMet,
}

/// Absent live object and generation zero are distinct from an actual
/// metageneration. A missing object can never satisfy a metageneration match.
pub fn check_version(
    live: Option<(i64, i64)>,
    generation: Option<i64>,
    meta: Option<i64>,
) -> Result<(), Refusal> {
    if generation.is_some_and(|n| live.map_or(0, |v| v.0) != n)
        || meta.is_some_and(|n| live.map(|v| v.1) != Some(n))
    {
        return Err(Refusal::ConditionNotMet);
    }
    Ok(())
}

fn number(text: &str) -> Result<u64, Refusal> {
    if text.len() > 18 || !text.bytes().all(|b| b.is_ascii_digit()) {
        return Err(Refusal::Invalid);
    }
    text.parse().map_err(|_| Refusal::Invalid)
}

/// A weak tag, a date, or multiple If-Range values cannot resume a download.
/// Use u64 for header arithmetic even for 32-bit browser targets.
pub fn media<'a>(
    bytes: &'a [u8],
    tag: &str,
    range: &str,
    if_range: &[&str],
) -> Result<Media<'a>, Refusal> {
    if range.is_empty() || (!if_range.is_empty() && if_range != [tag]) {
        return Ok(Media::Full(bytes));
    }
    let (start, end) = range
        .strip_prefix("bytes=")
        .and_then(|s| s.split_once('-'))
        .ok_or(Refusal::Invalid)?;
    let size = bytes.len() as u64;
    let (first, limit) = if start.is_empty() {
        (size.saturating_sub(number(end)?), size)
    } else {
        let first = number(start)?;
        let limit = if end.is_empty() {
            size
        } else {
            let last = number(end)?;
            if last < first {
                return Err(Refusal::Invalid);
            }
            size.min(last + 1)
        };
        (first, limit)
    };
    if first >= size {
        return Err(Refusal::RequestedRangeNotSatisfiable);
    }
    Ok(Media::Partial {
        first: first as usize,
        bytes: &bytes[first as usize..limit as usize],
    })
}
