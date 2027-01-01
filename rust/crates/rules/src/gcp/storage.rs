//! The JSON API of Cloud Storage: what buckets, objects and uploads may be,
//! which version a request expects and which bytes a download gives.
use alloc::{
    borrow::Cow,
    format,
    string::{String, ToString},
};

// Local budgets.
pub const BUCKETS: i64 = 100;
pub const OBJECTS: i64 = 10_000;
pub const OBJECT_BYTES: usize = 1 << 20;
pub const STORED_BYTES: i64 = 64 << 20;
pub const UPLOADS: i64 = 100;
pub const UPLOAD_SECONDS: i64 = 7 * 86_400;
/// The unit of the parts of a resumable upload.
const CHUNK: u64 = 256 << 10;

/// What a caller gets for a refused request: the HTTP code, Google's name of
/// the reason and a text.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Refusal {
    pub code: u16,
    pub reason: &'static str,
    pub message: Cow<'static, str>,
}
pub type Check<T = ()> = Result<T, Refusal>;

fn refusal(code: u16, reason: &'static str, message: impl Into<Cow<'static, str>>) -> Refusal {
    Refusal {
        code,
        reason,
        message: message.into(),
    }
}
pub fn invalid(message: impl Into<Cow<'static, str>>) -> Refusal {
    refusal(400, "invalid", message)
}
/// Permissions follow the owner of the project.
pub fn denied(permission: &str) -> Refusal {
    refusal(
        403,
        "forbidden",
        format!(
            "The selected identity does not have {permission} access. Permission '{permission}' denied on resource (or it may not exist)."
        ),
    )
}
pub fn missing(message: impl Into<Cow<'static, str>>) -> Refusal {
    refusal(404, "notFound", message)
}
pub fn absent() -> Refusal {
    missing("The requested resource was not found.")
}
pub fn wrong_method(message: &'static str) -> Refusal {
    refusal(405, "methodNotAllowed", message)
}
pub fn conflict(message: &'static str) -> Refusal {
    refusal(409, "conflict", message)
}
pub fn too_large() -> Refusal {
    refusal(
        413,
        "uploadTooLarge",
        "Request exceeds the documented local byte budget.",
    )
}
pub fn quota() -> Refusal {
    refusal(
        429,
        "rateLimitExceeded",
        "The local Storage state budget is exhausted.",
    )
}
pub fn unserved(what: &str) -> Refusal {
    refusal(
        501,
        "notImplemented",
        format!("The simulator does not serve {what}."),
    )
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

pub fn storage_class(given: &str) -> Check {
    if matches!(given, "" | "STANDARD") {
        Ok(())
    } else {
        Err(invalid("Only STANDARD storage is implemented."))
    }
}

pub fn location(given: &str) -> Check<String> {
    let location = match given.to_ascii_uppercase() {
        empty if empty.is_empty() => "US".to_string(),
        given => given,
    };
    if matches!(
        location.as_str(),
        "US" | "EU" | "US-EAST1" | "US-WEST1" | "ASIA-NORTHEAST1" | "EUROPE-WEST1"
    ) {
        Ok(location)
    } else {
        Err(invalid("Unsupported local bucket location."))
    }
}

/// Custom metadata. The bounds are numbers of bytes.
pub fn metadata<'a>(fields: impl ExactSizeIterator<Item = (&'a str, &'a str)>) -> Check {
    if fields.len() > 16 {
        return Err(invalid("At most 16 custom metadata entries are supported."));
    }
    let broken = |text: &str| text.contains(['\0', '\r', '\n']);
    for (name, value) in fields {
        if !(1..=64).contains(&name.len()) || value.len() > 256 || broken(name) || broken(value) {
            return Err(invalid("Invalid bounded custom metadata."));
        }
    }
    Ok(())
}

/// The generation and the metageneration of a live object.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Version {
    pub generation: i64,
    pub metageneration: i64,
}

/// The versions that a request expects of a live object.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Condition {
    /// 0 expects that there is no object.
    pub generation: Option<i64>,
    pub metageneration: Option<i64>,
}

impl Condition {
    pub fn check(&self, live: Option<Version>) -> Check {
        let generation = live.map_or(0, |v| v.generation);
        let metageneration = live.map(|v| v.metageneration);
        if self.generation.is_some_and(|n| n != generation)
            || self
                .metageneration
                .is_some_and(|n| Some(n) != metageneration)
        {
            return Err(refusal(
                412,
                "conditionNotMet",
                "At least one of the generation or metageneration preconditions was not met.",
            ));
        }
        Ok(())
    }
}

/// Whether the byte budget has room for more bytes. What takes no more room is
/// always accepted.
pub fn reserve(stored: i64, more: i64) -> Check {
    if more > 0 && more > STORED_BYTES - stored {
        Err(quota())
    } else {
        Ok(())
    }
}

/// A number of at most 18 digits.
fn number(text: &str) -> Option<u64> {
    if text.len() > 18 || !text.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    text.parse().ok()
}

/// Reads one range of the forms a-b, a- and -n for size bytes, and gives its
/// first and last byte.
pub fn byte_range(value: &str, size: usize) -> Check<(usize, usize)> {
    let wrong = || invalid("Range must name one byte range.");
    let (start, end) = value
        .strip_prefix("bytes=")
        .and_then(|range| range.split_once('-'))
        .ok_or_else(wrong)?;
    let size = size as u64;
    let (first, last) = if start.is_empty() {
        (size.saturating_sub(number(end).ok_or_else(wrong)?), size)
    } else {
        let first = number(start).ok_or_else(wrong)?;
        let last = match end {
            "" => size,
            _ => number(end).ok_or_else(wrong)?,
        };
        if last < first && !end.is_empty() {
            return Err(wrong());
        }
        (first, last)
    };
    if first >= size {
        return Err(refusal(
            416,
            "requestedRangeNotSatisfiable",
            "The requested range cannot be satisfied.",
        ));
    }
    Ok((first as usize, last.min(size - 1) as usize))
}

/// A request on the URL of a resumable upload.
#[derive(Debug)]
pub struct Part {
    /// Where its bytes begin in the content. None asks how much was received.
    first: Option<u64>,
    /// The size of the content, None while the client does not say it.
    total: Option<u64>,
    len: u64,
}

/// What a part changes.
#[derive(Debug, PartialEq, Eq)]
pub struct Step {
    /// How many of its bytes were received before. They are kept as they are.
    pub skip: usize,
    pub last: bool,
}

impl Part {
    /// Reads the Content-Range of a request with so many bytes.
    pub fn parse(range: &str, len: usize) -> Check<Self> {
        let len = len as u64;
        if range.is_empty() {
            // All of the content in one request.
            return Ok(Self {
                first: Some(0),
                total: Some(len),
                len,
            });
        }
        let wrong = || {
            invalid(
                "Content-Range must have the form bytes FIRST-LAST/TOTAL or bytes */TOTAL, where TOTAL can be *.",
            )
        };
        let digits = |text: &str| number(text).filter(|_| !text.is_empty()).ok_or_else(wrong);
        let (span, size) = range
            .strip_prefix("bytes ")
            .and_then(|v| v.split_once('/'))
            .ok_or_else(wrong)?;
        let first = match span {
            "*" => None,
            _ => {
                let (first, last) = span.split_once('-').ok_or_else(wrong)?;
                Some((digits(first)?, digits(last)?))
            }
        };
        let total = match size {
            "*" => None,
            _ => Some(digits(size)?),
        };
        let Some((first, last)) = first else {
            if len != 0 {
                return Err(invalid(
                    "A request with Content-Range bytes */TOTAL carries no content.",
                ));
            }
            return Ok(Self {
                first: None,
                total,
                len,
            });
        };
        if last + 1 != first + len || total.is_some_and(|total| last >= total) {
            return Err(invalid(
                "Content-Range does not match the length of the content.",
            ));
        }
        Ok(Self {
            first: Some(first),
            total,
            len,
        })
    }

    /// What the part does to an upload that has received so many bytes. declared
    /// is the size of the content that the upload began with.
    pub fn step(&self, received: usize, declared: Option<u64>, metadata: bool) -> Check<Step> {
        const MOST: u64 = OBJECT_BYTES as u64;
        let had = received as u64;
        if self.total.zip(declared).is_some_and(|(a, b)| a != b) {
            return Err(invalid(
                "The size of the content differs from the size that this upload began with.",
            ));
        }
        if self.total.is_some_and(|total| total > MOST) {
            return Err(too_large());
        }
        let end = self.first.unwrap_or(had) + self.len;
        let last = self.total == Some(end);
        if !last && metadata {
            return Err(invalid(
                "X-Goog-Meta headers belong to the last request of a resumable upload.",
            ));
        }
        let Some(first) = self.first else {
            return Ok(Step { skip: 0, last });
        };
        if first > had {
            return Err(invalid(format!(
                "The upload has received {had} bytes. Continue from there."
            )));
        }
        if !last && !self.len.is_multiple_of(CHUNK) {
            return Err(invalid(
                "Every part but the last must be a multiple of 262144 bytes (256 KiB).",
            ));
        }
        if end > MOST {
            return Err(too_large());
        }
        if self.total.is_some_and(|total| had > total) {
            return Err(invalid(
                "The upload has received more bytes than the size of the content.",
            ));
        }
        Ok(Step {
            skip: (had - first).min(self.len) as usize,
            last,
        })
    }
}

/// Whether a selector is a star or names members of the response.
pub fn fields(selector: &str) -> bool {
    selector == "*"
        || selector.split(',').all(|field| {
            let mut bytes = field.bytes();
            bytes.next().is_some_and(|b| b.is_ascii_alphabetic())
                && bytes.all(|b| b.is_ascii_alphanumeric())
        })
}

/// The entry of a list that a name with the prefix belongs to, and whether it is
/// a common prefix. A delimiter in the prefix itself does not count.
pub fn entry<'a>(name: &'a str, prefix: &str, delimiter: &str) -> (&'a str, bool) {
    let after = name.strip_prefix(prefix).filter(|_| !delimiter.is_empty());
    match after.and_then(|after| after.find(delimiter)) {
        Some(at) => (&name[..prefix.len() + at + delimiter.len()], true),
        None => (name, false),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::vec::Vec;

    fn code<T>(result: Check<T>) -> u16 {
        result.err().map_or(200, |refusal| refusal.code)
    }

    #[test]
    fn a_range_is_one_of_the_bytes_that_there_are() {
        for range in ["bytes=-3", "bytes=7-", "bytes=7-999999999999999999"] {
            assert_eq!(byte_range(range, 10), Ok((7, 9)), "{range}");
        }
        assert_eq!(byte_range("bytes=2-4", 10), Ok((2, 4)));
        assert_eq!(byte_range("bytes=-99", 10), Ok((0, 9)));
        for range in [
            "bytes=5-2",
            "bytes=+2-",
            "bytes=-",
            "bytes=0-1,2-3",
            "bytes=0000000000000000000-",
            "0-1",
        ] {
            assert_eq!(code(byte_range(range, 10)), 400, "{range}");
        }
        for (range, size) in [("bytes=-0", 10), ("bytes=10-", 10), ("bytes=-1", 0)] {
            assert_eq!(code(byte_range(range, size)), 416, "{range}");
        }
    }

    #[test]
    fn a_missing_object_has_generation_zero_and_no_metageneration() {
        let live = Some(Version {
            generation: 7,
            metageneration: 2,
        });
        let check = |live, generation, metageneration| {
            let condition = Condition {
                generation,
                metageneration,
            };
            code(condition.check(live))
        };
        assert_eq!(check(None, Some(0), None), 200);
        assert_eq!(check(None, None, Some(1)), 412);
        assert_eq!(check(live, Some(7), Some(2)), 200);
        assert_eq!(check(live, Some(7), Some(1)), 412);
        assert_eq!(check(live, Some(0), None), 412);
    }

    #[test]
    fn names_and_metadata_are_bounded_in_bytes() {
        assert!(bucket_name("sdk-exact.us"));
        for bad in [
            "ab",
            "a..bc",
            "127.0.0.1",
            "google-local",
            "bad/segment",
            "-test",
        ] {
            assert!(!bucket_name(bad), "{bad}");
        }
        for name in ["a/b", "a//b", "a%2Fb", "a/../b", "雪", "/leading", "tail/"] {
            assert!(object_name(name), "{name}");
        }
        for name in [".", "..", "no\n", "", &"雪".repeat(342)] {
            assert!(!object_name(name), "{name}");
        }
        let (key, value) = ("界".repeat(21), "é".repeat(128));
        let names: Vec<_> = (0..17).map(|i| format!("{i:x}{key}")).collect();
        let given = |count: usize| metadata(names[..count].iter().map(|k| (&**k, &*value)));
        assert_eq!((code(given(16)), code(given(17))), (200, 400));
        for (name, text) in [
            ("", ""),
            (&*format!("{key}aa"), ""),
            ("a", &*format!("{value}x")),
            ("x\0", ""),
            ("a", "\r"),
        ] {
            assert_eq!(code(metadata([(name, text)].into_iter())), 400);
        }
    }

    #[test]
    fn a_part_only_extends_what_was_received() {
        let unit = 256 << 10;
        let step = |range, len, received, declared, metadata| {
            Part::parse(range, len)
                .unwrap()
                .step(received, declared, metadata)
        };
        let done = |skip, last| Ok(Step { skip, last });
        let first = "bytes 0-262143/*";
        assert_eq!(step(first, unit, 0, None, false), done(0, false));
        assert_eq!(step(first, unit, unit, None, false), done(unit, false));
        assert_eq!(code(step(first, unit, 0, None, true)), 400);
        let last = "bytes 262143-262145/262146";
        assert_eq!(code(step(last, 3, 0, None, false)), 400);
        assert_eq!(step(last, 3, unit, None, true), done(1, true));
        assert_eq!(code(step(last, 3, unit, Some(262_147), false)), 400);
        assert_eq!(step("bytes */262144", 0, unit, None, false), done(0, true));
        assert_eq!(code(step("bytes 0-1/*", 2, 0, None, false)), 400);
        assert_eq!(code(step("bytes */1048577", 0, 0, None, false)), 413);
        for range in [
            "bytes */*",
            "bytes 0-1/2",
            "bytes 0-0/0",
            "bytes +0-0/*",
            "bytes 0-0/9999999999999999999",
        ] {
            assert_eq!(code(Part::parse(range, 1)), 400, "{range}");
        }
    }

    #[test]
    fn a_selector_names_members_and_a_delimiter_groups_names() {
        for selector in ["*", "name,size", "crc32c,md5Hash"] {
            assert!(fields(selector), "{selector}");
        }
        for selector in [
            "",
            ",",
            "name,",
            "*,name",
            "items(name)",
            "a/b",
            "1a",
            "n e",
        ] {
            assert!(!fields(selector), "{selector}");
        }
        for name in ["親/子/", "親/子/a", "親/子/b/c"] {
            assert_eq!(entry(name, "親/", "/"), ("親/子/", true));
            assert_eq!(entry(name, "親/", ""), (name, false));
        }
        assert_eq!(entry("親/子", "親/", "/"), ("親/子", false));
    }
}
