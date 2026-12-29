//! Object routing, selectors and read conditions for the S3 path API.
use super::{Failure, valid_name};
use alloc::{format, string::String};
use core::ops::Range;

pub fn permission(method: &str, bucket: &str, key: &str, version: bool) -> (&'static str, String) {
    let op = match (method, version) {
        ("PUT", _) => "s3:PutObject",
        ("DELETE", true) => "s3:DeleteObjectVersion",
        ("DELETE", false) => "s3:DeleteObject",
        (_, true) => "s3:GetObjectVersion",
        _ => "s3:GetObject",
    };
    (op, format!("arn:aws:s3:::{bucket}/{key}"))
}
pub(super) fn valid(s: &str) -> bool {
    s.chars()
        .all(|c| c >= ' ' && !matches!(c, '\u{fffe}' | '\u{ffff}'))
}
pub fn validate<'a>(
    method: &str,
    bucket: &str,
    key: &str,
    params: &'a [(String, String)],
    utf8: bool,
    version_utf8: bool,
) -> Result<&'a str, Failure> {
    if !valid_name(bucket) {
        return Err(Failure::new(
            "InvalidBucketName",
            "Use a DNS-compatible bucket name of 3–63 characters.",
        ));
    }
    if !utf8 || key.is_empty() || key.len() > 1024 || !valid(key) {
        return Err(Failure::new(
            "InvalidArgument",
            "Object keys must be valid printable UTF-8, at most 1024 bytes.",
        ));
    }
    if let Some((k, _)) = params
        .iter()
        .find(|(k, _)| !matches!(k.as_str(), "x-id" | "versionId"))
    {
        return Err(Failure::unsupported(format!(
            "Unsupported object query: {k}"
        )));
    }
    if let Some((_, v)) = params.iter().find(|(k, _)| k == "versionId") {
        if !version_utf8 || method == "PUT" || v.is_empty() || v.len() > 128 || !valid(v) {
            return Err(Failure::new(
                "InvalidArgument",
                "versionId must be printable UTF-8, 1–128 bytes, with GET, HEAD or DELETE.",
            ));
        }
        return Ok(v);
    }
    Ok("")
}

// Consume a complete entity tag. Commas are valid inside its quotes.
fn take_tag(input: &[u8]) -> Option<(bool, &[u8], &[u8])> {
    let strong = !input.starts_with(b"W/");
    let quoted = input.strip_prefix(b"W/").unwrap_or(input);
    let rest = quoted.strip_prefix(b"\"")?;
    let end = rest.iter().position(|&c| c == b'"')?;
    if rest[..end].iter().any(|&c| c <= 32 || c == 127) {
        return None;
    }
    Some((strong, &quoted[..end + 2], &rest[end + 1..]))
}
pub fn matches(mut input: &[u8], selected: &str) -> bool {
    input = input.trim_ascii();
    if input == b"*" {
        return true;
    }
    let mut found = false;
    while let Some((strong, tag, rest)) = take_tag(input) {
        found |= strong && tag == selected.as_bytes();
        let rest = rest.trim_ascii_start();
        if rest.is_empty() {
            return found;
        }
        let Some(tail) = rest.strip_prefix(b",") else {
            return false;
        };
        input = tail.trim_ascii_start();
    }
    false
}
pub fn none_matches(mut input: &[u8], selected: &str) -> bool {
    loop {
        input = input.trim_ascii_start();
        if input.starts_with(b"*") {
            return false;
        }
        if let Some(tail) = input.strip_prefix(b",") {
            input = tail;
            continue;
        }
        let Some((_, tag, rest)) = take_tag(input) else {
            return true;
        };
        if tag == selected.as_bytes() {
            return false;
        }
        input = rest;
    }
}
pub fn range(value: &str, size: usize) -> Result<Range<usize>, Failure> {
    let bad = || {
        Failure::new(
            "InvalidRange",
            "Only a valid single byte range is supported.",
        )
    };
    let (start, end) = value
        .strip_prefix("bytes=")
        .and_then(|v| v.split_once('-'))
        .ok_or_else(bad)?;
    if size == 0 || end.contains('-') {
        return Err(bad());
    }
    let parse = |v: &str| {
        v.parse::<i64>()
            .ok()
            .and_then(|n| usize::try_from(n).ok())
            .ok_or_else(bad)
    };
    if start.is_empty() {
        let bytes = parse(end)?;
        if bytes == 0 {
            return Err(bad());
        }
        return Ok(size.saturating_sub(bytes)..size);
    }
    let begin = parse(start)?;
    let limit = if end.is_empty() {
        size
    } else {
        parse(end)?.saturating_add(1).min(size)
    };
    if begin >= limit {
        return Err(bad());
    }
    Ok(begin..limit)
}

pub fn versioning(bucket: &str, params: &[(String, String)], list: bool) -> Result<(), Failure> {
    if !valid_name(bucket) {
        return Err(Failure::new(
            "InvalidBucketName",
            "Use a DNS-compatible bucket name of 3–63 characters.",
        ));
    }
    if params.iter().any(|(key, _)| key == "delete") {
        return Err(Failure::new(
            "InvalidArgument",
            "Use POST with an empty delete query and no other selector.",
        ));
    }
    let kind = if !list || params.iter().any(|(k, _)| k == "versioning") {
        "versioning"
    } else if params.iter().any(|(k, _)| k == "publicAccessBlock") {
        "publicAccessBlock"
    } else {
        "versions"
    };
    let list = kind == "versions";
    for (key, _) in params {
        if key != kind
            && key != "x-id"
            && !(list
                && matches!(
                    key.as_str(),
                    "prefix"
                        | "delimiter"
                        | "max-keys"
                        | "encoding-type"
                        | "key-marker"
                        | "version-id-marker"
                ))
        {
            return Err(Failure::new(
                "InvalidArgument",
                format!("Incompatible bucket query: {key}"),
            ));
        }
    }
    if params
        .iter()
        .find(|(key, _)| key == kind)
        .is_some_and(|(_, v)| !v.is_empty())
    {
        return Err(Failure::new(
            "InvalidArgument",
            "Bucket subresource must not have a value.",
        ));
    }
    Ok(())
}

pub struct Conditions<'a> {
    pub if_match: Option<&'a [u8]>,
    pub none: &'a [u8],
    pub range: &'a str,
    pub unmodified_failed: bool,
    pub unchanged: bool,
    pub if_range: &'a str,
    pub same_date: bool,
}

pub enum Representation {
    Full,
    Partial(Range<usize>),
    NotModified { keep_modified: bool },
    PreconditionFailed,
}

// The direct S3 shortcuts take precedence over range validation. The
// remaining conditional headers are processed in ServeContent order.
pub fn select(c: Conditions<'_>, etag: &str, size: usize) -> Result<Representation, Failure> {
    if c.if_match.is_some_and(|v| !matches(v, etag)) {
        return Err(Failure::new("PreconditionFailed", "ETag does not match."));
    }
    if c.none == b"*" || c.none == etag.as_bytes() {
        return Ok(Representation::NotModified {
            keep_modified: true,
        });
    }
    let bytes = (!c.range.is_empty())
        .then(|| range(c.range, size))
        .transpose()?;
    if c.if_match.is_none() && c.unmodified_failed {
        return Ok(Representation::PreconditionFailed);
    }
    if !none_matches(c.none, etag) || c.none.is_empty() && c.unchanged {
        return Ok(Representation::NotModified {
            keep_modified: false,
        });
    }
    Ok(match bytes {
        Some(r)
            if c.if_range.is_empty()
                || take_tag(c.if_range.as_bytes())
                    .is_some_and(|(strong, tag, _)| strong && tag == etag.as_bytes())
                || c.same_date =>
        {
            Representation::Partial(r)
        }
        _ => Representation::Full,
    })
}
