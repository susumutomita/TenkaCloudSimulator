//! S3 multipart admission and selection. The provider holds one transaction
//! from bucket lookup through the last part or object write.
use super::Failure;
use crate::{aws::REGIONS, store::MAX_OBJECT_BYTES};
use alloc::{format, string::String};

pub mod checksum;
pub const XML_LIMIT: usize = 1 << 20;
pub const PARTS: usize = 10_000;
type Result<T> = core::result::Result<T, Failure>;

pub fn invalid(message: &'static str) -> Failure {
    Failure::new("InvalidArgument", message)
}
fn valid(s: &str) -> bool {
    s.chars()
        .all(|c| c >= ' ' && !matches!(c, '\u{fffe}' | '\u{ffff}'))
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Operation {
    Create,
    Part,
    Abort,
    Complete,
    List,
    Parts,
}
use Operation::*;

pub struct Query<'a>(pub &'a [(String, String)]);
impl<'a> Query<'a> {
    pub fn field(&self, name: &str) -> Option<&'a str> {
        self.0
            .iter()
            .find(|(k, _)| k == name)
            .map(|(_, v)| v.as_str())
    }
    pub fn get(&self, name: &str) -> &'a str {
        self.field(name).unwrap_or_default()
    }
    pub fn operation(
        &self,
        method: &str,
        bucket_level: bool,
        utf8_id: bool,
        conditional: bool,
    ) -> Result<Operation> {
        let uploads = self.field("uploads");
        let id = self.field("uploadId");
        let (op, allowed): (_, &[&str]) = match (bucket_level, method) {
            (true, "GET") if uploads.is_some() => (
                List,
                &[
                    "uploads",
                    "prefix",
                    "max-uploads",
                    "key-marker",
                    "upload-id-marker",
                ],
            ),
            (false, "POST") if uploads.is_some() => (Create, &["uploads"]),
            (false, "PUT") if id.is_some() => (Part, &["uploadId", "partNumber"]),
            (false, "POST") if id.is_some() => (Complete, &["uploadId"]),
            (false, "DELETE") if id.is_some() => (Abort, &["uploadId"]),
            (false, "GET") if id.is_some() => {
                (Parts, &["uploadId", "max-parts", "part-number-marker"])
            }
            _ => return Err(invalid("Invalid multipart method or resource.")),
        };
        for (k, _) in self.0 {
            if k != "x-id" && !allowed.contains(&k.as_str()) {
                return Err(Failure::unsupported(format!(
                    "Unsupported multipart query: {k}"
                )));
            }
        }
        if uploads.is_some_and(|v| !v.is_empty())
            || id.is_some_and(|v| v.len() != 32 || !valid(v) || !utf8_id)
        {
            return Err(invalid("Invalid multipart upload identifier."));
        }
        if conditional {
            return Err(Failure::unsupported(
                "Multipart conditional extensions are unsupported.",
            ));
        }
        Ok(op)
    }
    fn integer(&self, name: &str, default: usize, max: usize) -> Result<usize> {
        let Some(s) = self.field(name) else {
            return Ok(default);
        };
        s.parse::<i64>()
            .ok()
            .and_then(|n| usize::try_from(n).ok())
            .filter(|&n| n <= max)
            .ok_or_else(|| Failure::new("InvalidArgument", format!("Invalid {name}.")))
    }
    pub fn part(&self) -> Result<usize> {
        match self.integer("partNumber", 0, PARTS) {
            Ok(n) if n > 0 => Ok(n),
            _ => Err(invalid("partNumber must be 1–10000.")),
        }
    }
    pub fn parts(&self) -> Result<(usize, usize)> {
        Ok((
            self.integer("max-parts", 1000, 1000)?,
            self.integer("part-number-marker", 0, PARTS)?,
        ))
    }
    pub fn listing(&self, utf8: bool) -> Result<Selection<'a>> {
        let limit = self.integer("max-uploads", 1000, 1000)?;
        let prefix = self.get("prefix");
        let key = self.get("key-marker");
        let id = self.get("upload-id-marker");
        if !utf8
            || prefix.len() > 1024
            || key.len() > 1024
            || id.len() > 128
            || ![prefix, key, id].into_iter().all(valid)
            || !id.is_empty() && key.is_empty()
        {
            return Err(invalid("Invalid multipart listing cursor."));
        }
        Ok(Selection {
            limit,
            prefix,
            key,
            id,
        })
    }
}

pub struct Selection<'a> {
    pub limit: usize,
    pub prefix: &'a str,
    pub key: &'a str,
    pub id: &'a str,
}
impl Selection<'_> {
    pub fn start<'a>(&self, uploads: impl Iterator<Item = (&'a str, &'a str)>) -> Result<usize> {
        if self.id.is_empty() {
            return Ok(0);
        }
        uploads
            .enumerate()
            .find(|(_, entry)| *entry == (self.key, self.id))
            .map(|(i, _)| i + 1)
            .ok_or_else(|| {
                invalid("Multipart cursor upload no longer exists; restart the listing.")
            })
    }
    pub fn includes(&self, key: &str) -> bool {
        key.starts_with(self.prefix)
            && (self.key.is_empty() || key > self.key || key == self.key && !self.id.is_empty())
    }
}

pub fn region<'a>(mut region: &'a str, authorization: &'a str) -> Result<&'a str> {
    let bad = || invalid("Invalid multipart service or region scope.");
    if !authorization.is_empty() {
        let scope = authorization.split_once("Credential=").ok_or_else(bad)?.1;
        let mut fields = scope.split('/');
        if !fields.next().is_some_and(|key| key.starts_with("TCSIM")) {
            return Err(bad());
        }
        let signed = fields.nth(1).ok_or_else(bad)?;
        if fields.next() != Some("s3")
            || fields.next().is_none()
            || !region.is_empty() && signed != region
        {
            return Err(bad());
        }
        region = signed;
    }
    if region.is_empty() {
        region = "us-east-1";
    }
    if !REGIONS.contains(&region) {
        return Err(bad());
    }
    Ok(region)
}

pub fn empty(op: Operation, len: usize) -> Result<()> {
    if len == 0 {
        return Ok(());
    }
    Err(invalid(if op == Create {
        "CreateMultipartUpload requires an empty body."
    } else {
        "This multipart operation requires an empty body."
    }))
}
pub fn content_type<'a>(key: &str, bytes: &'a [u8]) -> Result<&'a str> {
    core::str::from_utf8(bytes)
        .ok()
        .filter(|s| (1..=1024).contains(&key.len()) && valid(key) && s.len() <= 1024 && valid(s))
        .ok_or_else(|| invalid("Invalid multipart key or Content-Type."))
}
pub fn capacity(count: i64) -> Result<()> {
    if count >= 1000 {
        return Err(Failure::new(
            "ServiceUnavailable",
            "Simulator multipart upload limit reached.",
        ));
    }
    Ok(())
}

pub fn part_size(bytes: usize) -> Result<()> {
    if bytes > MAX_OBJECT_BYTES {
        return Err(Failure::new(
            "EntityTooLarge",
            "Part exceeds the 8 MiB simulator limit.",
        ));
    }
    Ok(())
}
pub fn assembled(total: usize, bytes: usize, last: bool) -> Result<()> {
    if !last && bytes < 5 << 20 {
        return Err(Failure::new(
            "EntityTooSmall",
            "Every part except the final part must be at least 5 MiB.",
        ));
    }
    if total.saturating_add(bytes) > MAX_OBJECT_BYTES {
        return Err(Failure::new(
            "EntityTooLarge",
            "Completed object exceeds the 8 MiB simulator limit.",
        ));
    }
    Ok(())
}
pub fn sequence<'a>(parts: impl ExactSizeIterator<Item = (i64, &'a str)>) -> Result<()> {
    if !(1..=PARTS).contains(&parts.len()) {
        return Err(Failure::new(
            "MalformedXML",
            "Complete requires 1–10000 ordered parts.",
        ));
    }
    let mut previous = 0;
    for (n, etag) in parts {
        if n <= previous || n > PARTS as i64 {
            return Err(Failure::new(
                "InvalidPartOrder",
                "Part numbers must be strictly increasing within 1–10000.",
            ));
        }
        previous = n;
        if etag.len() != 34 || !etag.starts_with('"') || !etag.ends_with('"') {
            return Err(Failure::new(
                "InvalidPart",
                "Part ETag must match the stored quoted MD5.",
            ));
        }
    }
    Ok(())
}
