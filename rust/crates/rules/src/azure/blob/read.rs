//! Conditions and downloads. The adapter parses dates and ETags, and refuses
//! a header that is given twice.
use super::{Refusal, refuse};

pub const NOT_MODIFIED: Refusal = refuse(304, "NotModified", "");
pub const CONDITION: Refusal = refuse(412, "ConditionNotMet", "The condition was not met.");
pub const RANGE: Refusal = header("Only bytes=start-end or bytes=start- is supported.");
pub const NO_RANGE: Refusal = refuse(
    416,
    "InvalidRange",
    "The specified range is not satisfiable.",
);
pub const RANGE_MD5: Refusal = header("Range MD5 requires a single range and value true.");
pub const RANGE_CRC64: Refusal = header("Range CRC64 requires a single range and value true.");
pub const CHECKSUMS: Refusal = header("Select either range MD5 or CRC64, not both.");
pub const CHECKSUM_SIZE: Refusal = size("Range checksums are limited to four MiB.");
pub const STRUCTURED_SIZE: Refusal =
    size("A local structured response is limited to one four MiB segment.");
/// The bytes one checksum can cover.
pub const MAX_CHECKED: usize = 4 << 20;

const fn header(text: &'static str) -> Refusal {
    refuse(400, "InvalidHeaderValue", text)
}
const fn size(text: &'static str) -> Refusal {
    refuse(400, "OutOfRangeInput", text)
}

#[derive(Debug, PartialEq, Eq)]
pub enum Checksum {
    None,
    Md5,
    Crc64,
}

/// The values of the headers that select a part. A header without a value is
/// present too.
#[derive(Default)]
pub struct Headers<'a> {
    pub range: Option<&'a str>,
    pub native_range: Option<&'a str>,
    pub md5: Option<&'a str>,
    pub crc64: Option<&'a str>,
}

pub struct Admitted<'a>(Headers<'a>);

#[derive(Debug, PartialEq, Eq)]
pub enum Download<'a> {
    Full(&'a [u8]),
    Partial {
        first: usize,
        bytes: &'a [u8],
        checksum: Checksum,
    },
}

#[derive(Default)]
pub struct Conditions<'a> {
    pub if_match: Option<&'a str>,
    pub if_none_match: Option<&'a str>,
    /// Seconds since 1970.
    pub modified_since: Option<i64>,
}

/// The stored revision that a condition is checked against.
#[derive(Clone, Copy)]
pub struct Revision<'a> {
    pub etag: &'a str,
    pub modified: i64,
}

impl Conditions<'_> {
    /// A blob that is absent can be created unless a revision was required.
    /// If-None-Match says "not modified" only to a reader.
    pub fn check(&self, current: Option<Revision<'_>>, read: bool) -> Result<(), Refusal> {
        if read
            && let (Some(stored), Some(since)) = (current, self.modified_since)
            && stored.modified <= since
        {
            return Err(NOT_MODIFIED);
        }
        let matches = |tag: &str| current.is_some_and(|stored| tag == "*" || tag == stored.etag);
        if self.if_match.is_some_and(|tag| !matches(tag)) {
            return Err(CONDITION);
        }
        if self.if_none_match.is_some_and(matches) {
            return Err(if read { NOT_MODIFIED } else { CONDITION });
        }
        Ok(())
    }
}

impl<'a> Headers<'a> {
    /// What is wrong whether or not the blob exists.
    pub fn admit(self) -> Result<Admitted<'a>, Refusal> {
        if let Some(value) = self.crc64 {
            if self.md5.is_some() {
                return Err(CHECKSUMS);
            }
            if value != "true" || (self.range.is_none() && self.native_range.is_none()) {
                return Err(RANGE_CRC64);
            }
        }
        Ok(Admitted(self))
    }
}

fn position(value: &str) -> Result<u64, Refusal> {
    if !value.bytes().all(|b| b.is_ascii_digit()) {
        return Err(RANGE);
    }
    value.parse::<i64>().map(|n| n as u64).map_err(|_| RANGE)
}

impl Admitted<'_> {
    /// Only a successfully loaded, integrity-checked revision reaches this
    /// point. A refusal never carries any data or object length.
    pub fn select<'a>(&self, data: &'a [u8]) -> Result<Download<'a>, Refusal> {
        let h = &self.0;
        let range = h.native_range.or(h.range);
        if h.md5
            .is_some_and(|value| value != "true" || range.is_none())
        {
            return Err(RANGE_MD5);
        }
        let Some(raw) = range else {
            return Ok(Download::Full(data));
        };
        if raw.len() > 128 {
            return Err(RANGE);
        }
        let (start, end) = raw
            .strip_prefix("bytes=")
            .and_then(|s| s.split_once('-'))
            .ok_or(RANGE)?;
        let start = position(start)?;
        let total = data.len() as u64;
        let limit = if end.is_empty() {
            total
        } else {
            total.min(position(end)? + 1)
        };
        if start >= limit {
            return Err(NO_RANGE);
        }
        let checksum = if h.md5.is_some() {
            Checksum::Md5
        } else if h.crc64.is_some() {
            Checksum::Crc64
        } else {
            Checksum::None
        };
        if checksum != Checksum::None && limit - start > MAX_CHECKED as u64 {
            return Err(CHECKSUM_SIZE);
        }
        Ok(Download::Partial {
            first: start as usize,
            bytes: &data[start as usize..limit as usize],
            checksum,
        })
    }
}
