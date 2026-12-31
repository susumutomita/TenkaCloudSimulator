//! Azure Blob conditions, properties and downloads. Header cardinality, dates and ETags are parsed by the
//! adapter. Check CRC64 header admission after authorization but before load.
#[derive(Debug, PartialEq, Eq)]
pub enum Refusal {
    InvalidHeaderValue,
    InvalidRange,
    OutOfRangeInput,
    NotModified,
    ConditionNotMet,
}

#[derive(Debug, PartialEq, Eq)]
pub enum Checksum {
    None,
    Md5,
    Crc64,
}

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
    pub modified_since: Option<i64>,
}

impl Conditions<'_> {
    /// An absent blob can be created unless an existing revision was required.
    /// A matching If-None-Match on a write is always 412, never 304.
    pub fn check_write(&self, current: Option<&str>) -> Result<(), Refusal> {
        let matches = |tag: &str| current.is_some_and(|stored| tag == "*" || tag == stored);
        if self.if_match.is_some_and(|tag| !matches(tag)) || self.if_none_match.is_some_and(matches)
        {
            return Err(Refusal::ConditionNotMet);
        }
        Ok(())
    }
}

impl<'a> Headers<'a> {
    pub fn admit(self) -> Result<Admitted<'a>, Refusal> {
        if let Some(value) = self.crc64
            && (value != "true"
                || self.md5.is_some()
                || (self.range.is_none() && self.native_range.is_none()))
        {
            return Err(Refusal::InvalidHeaderValue);
        }
        Ok(Admitted(self))
    }
}

fn position(value: &str) -> Result<u64, Refusal> {
    if !value.bytes().all(|b| b.is_ascii_digit()) {
        return Err(Refusal::InvalidHeaderValue);
    }
    value
        .parse::<i64>()
        .map(|n| n as u64)
        .map_err(|_| Refusal::InvalidHeaderValue)
}

impl Admitted<'_> {
    /// Only a successfully loaded, integrity-checked revision reaches this
    /// point. A refusal never carries any data or object length.
    pub fn select<'a>(
        self,
        data: &'a [u8],
        etag: &str,
        modified: i64,
        conditions: Conditions<'_>,
    ) -> Result<Download<'a>, Refusal> {
        if conditions
            .modified_since
            .is_some_and(|since| modified <= since)
        {
            return Err(Refusal::NotModified);
        }
        let matches = |tag: &str| tag == "*" || tag == etag;
        if conditions.if_match.is_some_and(|tag| !matches(tag)) {
            return Err(Refusal::ConditionNotMet);
        }
        if conditions.if_none_match.is_some_and(matches) {
            return Err(Refusal::NotModified);
        }
        let h = self.0;
        let range = h.native_range.or(h.range);
        if let Some(value) = h.md5
            && (value != "true" || range.is_none())
        {
            return Err(Refusal::InvalidHeaderValue);
        }
        let Some(raw) = range else {
            return Ok(Download::Full(data));
        };
        if raw.len() > 128 {
            return Err(Refusal::InvalidHeaderValue);
        }
        let (start, end) = raw
            .strip_prefix("bytes=")
            .and_then(|s| s.split_once('-'))
            .ok_or(Refusal::InvalidHeaderValue)?;
        let start = position(start)?;
        let total = data.len() as u64;
        let limit = if end.is_empty() {
            total
        } else {
            total.min(position(end)? + 1)
        };
        if start >= limit {
            return Err(Refusal::InvalidRange);
        }
        let checksum = if h.md5.is_some() {
            Checksum::Md5
        } else if h.crc64.is_some() {
            Checksum::Crc64
        } else {
            Checksum::None
        };
        if checksum != Checksum::None && limit - start > 4 << 20 {
            return Err(Refusal::OutOfRangeInput);
        }
        Ok(Download::Partial {
            first: start as usize,
            bytes: &data[start as usize..limit as usize],
            checksum,
        })
    }
}

pub const MAX_METADATA_BYTES: usize = 8 << 10;
pub const MAX_METADATA_FIELDS: usize = 32;

/// Validate already decoded, canonical stored fields. The adapter must
/// separately compare the original bytes with the canonical JSON encoding.
pub fn stored_metadata<'a>(
    encoded_len: usize,
    fields: impl IntoIterator<Item = (&'a str, &'a str)>,
) -> bool {
    if !(2..=MAX_METADATA_BYTES).contains(&encoded_len) {
        return false;
    }
    let mut previous = None;
    for (index, (key, value)) in fields.into_iter().enumerate() {
        if index >= MAX_METADATA_FIELDS
            || previous.is_some_and(|p| p >= key)
            || key.len() > 128
            || !matches!(key.as_bytes().first(), Some(b'a'..=b'z' | b'_'))
            || !key
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'_')
            || !value.bytes().all(|b| (0x20..=0x7e).contains(&b))
        {
            return false;
        }
        previous = Some(key);
    }
    true
}

/// Bounds checked before reading a stored blob body. Dates, metadata and
/// the stored digest are verified separately in the same read transaction.
pub fn stored_properties(name: &str, tag: &str, content_type: &str, length: i64) -> bool {
    (0..=8 << 20).contains(&length)
        && stored_tag(tag)
        && blob_name(name)
        && content_type.len() <= 256
        && !content_type.trim().is_empty()
        && !content_type.bytes().any(|b| b < 0x20 || b == 0x7f)
}

pub fn blob_name(name: &str) -> bool {
    !name.is_empty()
        && name.chars().count() <= 1024
        && name.matches('/').count() < 254
        && !name
            .chars()
            .any(|c| c.is_control() || matches!(c, '\u{fffe}' | '\u{ffff}'))
}
pub fn container_name(name: &str) -> bool {
    (3..=63).contains(&name.len())
        && !name.starts_with('-')
        && !name.ends_with('-')
        && !name.contains("--")
        && name
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

pub fn stored_tag(tag: &str) -> bool {
    let Some(hex) = tag.strip_prefix("\"0x").and_then(|s| s.strip_suffix('"')) else {
        return false;
    };
    hex.len() == 32 && hex.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'))
}

#[cfg(test)]
mod tests;
