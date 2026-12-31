//! Cloud Storage media transfers, after project authorization and generation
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

/// Metadata from the strict string map decoder. Bounds are UTF-8 byte counts.
pub fn valid_metadata<'a>(fields: impl IntoIterator<Item = (&'a str, &'a str)>) -> bool {
    fields
        .into_iter()
        .enumerate()
        .all(|(index, (name, value))| {
            index < 16
                && (1..=64).contains(&name.len())
                && value.len() <= 256
                && !name.contains(['\0', '\r', '\n'])
                && !value.contains(['\0', '\r', '\n'])
        })
}

/// The adapter checks both digests and parses the MIME type on the same
/// snapshot. A rejected stored revision is an internal error, never a 404.
pub struct StoredRevision<'a> {
    pub generation: i64,
    pub metageneration: i64,
    pub bytes: usize,
    pub content_type: &'a str,
}

impl StoredRevision<'_> {
    pub fn valid(&self, limit: usize, digests_match: bool, mime_valid: bool) -> bool {
        self.generation > 0
            && self.metageneration > 0
            && self.bytes <= limit
            && digests_match
            && mime_valid
            && !self.content_type.is_empty()
            && self.content_type.len() <= 256
            && !self.content_type.contains(['\r', '\n'])
    }
}

pub fn bucket_name(name: &str) -> bool {
    let edge = |b: &u8| b.is_ascii_lowercase() || b.is_ascii_digit();
    (3..=222).contains(&name.len())
        && name.as_bytes().first().is_some_and(edge)
        && name.as_bytes().last().is_some_and(edge)
        && !name.starts_with("goog")
        && !name.contains("google")
        && name.parse::<core::net::Ipv4Addr>().is_err()
        && name.split('.').all(|s| {
            (1..=63).contains(&s.len()) && s.bytes().all(|b| edge(&b) || matches!(b, b'-' | b'_'))
        })
}
pub fn object_name(name: &str) -> bool {
    (1..=1024).contains(&name.len())
        && !matches!(name, "." | "..")
        && !name.contains(['\0', '\r', '\n'])
}

pub const OBJECT_BYTES: usize = 1 << 20;
pub const SESSION_SECONDS: i64 = 7 * 86400;
pub const MAX_UPLOADS: i64 = 100;

#[derive(Debug, PartialEq, Eq)]
pub enum UploadError {
    Invalid,
    TooLarge,
}

/// A probe has no first byte. A missing total means that the client is
/// streaming and will announce the final size in a later request.
pub struct Part {
    first: Option<u64>,
    total: Option<u64>,
    len: u64,
}

impl Part {
    pub fn parse(range: &str, len: usize) -> Result<Self, UploadError> {
        use UploadError::*;
        if len > OBJECT_BYTES {
            return Err(TooLarge);
        }
        let len = len as u64;
        if range.is_empty() {
            return Ok(Self {
                first: Some(0),
                total: Some(len),
                len,
            });
        }
        let (span, size) = range
            .strip_prefix("bytes ")
            .and_then(|v| v.split_once('/'))
            .ok_or(Invalid)?;
        let parse = |s| number(s).map_err(|_| Invalid);
        let total = if size == "*" {
            None
        } else {
            Some(parse(size)?)
        };
        let first = if span == "*" {
            if len != 0 {
                return Err(Invalid);
            }
            None
        } else {
            let (a, b) = span.split_once('-').ok_or(Invalid)?;
            let (a, b) = (parse(a)?, parse(b)?);
            if b < a || b + 1 != a + len || total.is_some_and(|n| b >= n) {
                return Err(Invalid);
            }
            Some(a)
        };
        Ok(Self { first, total, len })
    }

    /// The offset into the submitted bytes after removing any overlap.
    /// Already acknowledged bytes always win, even after a restart.
    pub fn advance(
        &self,
        received: usize,
        declared: Option<u64>,
        has_metadata: bool,
    ) -> Result<(usize, bool), UploadError> {
        use UploadError::*;
        let had = received as u64;
        let end = self.first.unwrap_or(had) + self.len;
        if self.total.zip(declared).is_some_and(|(a, b)| a != b) {
            return Err(Invalid);
        }
        if self.total.is_some_and(|s| s > OBJECT_BYTES as u64) {
            return Err(TooLarge);
        }
        let done = self.total == Some(end);
        if !done && has_metadata {
            return Err(Invalid);
        }
        let Some(first) = self.first else {
            return Ok((0, done));
        };
        if first > had || (!done && !self.len.is_multiple_of(256 << 10)) {
            return Err(Invalid);
        }
        if end > OBJECT_BYTES as u64 {
            return Err(TooLarge);
        }
        if self.total.is_some_and(|n| had > n) {
            return Err(Invalid);
        }
        Ok(((had - first).min(self.len) as usize, done))
    }
}

/// The local JSON API accepts top-level member names only.
pub fn valid_fields(selector: &str) -> bool {
    selector == "*"
        || selector.split(',').all(|field| {
            field
                .as_bytes()
                .first()
                .is_some_and(u8::is_ascii_alphabetic)
                && field.bytes().all(|c| c.is_ascii_alphanumeric())
        })
}

/// Group only the suffix, so a delimiter in the requested prefix is literal.
pub fn listing_key<'a>(name: &'a str, prefix: &str, delimiter: &str) -> Option<(&'a str, bool)> {
    let suffix = name.strip_prefix(prefix)?;
    match delimiter {
        "" => Some((name, false)),
        "/" => Some(match suffix.find('/') {
            Some(i) => (&name[..prefix.len() + i + 1], true),
            None => (name, false),
        }),
        _ => None,
    }
}
