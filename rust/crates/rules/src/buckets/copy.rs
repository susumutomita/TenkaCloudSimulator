//! CopyObject selectors and source preconditions, evaluated before writing.
use super::{Failure, attributes::Algorithm, objects, valid_name};
use alloc::string::String;

pub struct Source {
    pub bucket: String,
    pub key: String,
    pub version: String,
}
pub fn invalid() -> Failure {
    Failure::new(
        "InvalidArgument",
        "Copy Source must mention the source bucket and key: sourcebucket/sourcekey, URL-encoded, with an optional ?versionId=.",
    )
}
// The service rejects access point ARNs before validating the key or query.
pub fn check_path(path: &[u8]) -> Result<(), Failure> {
    if path.starts_with(b"arn:") {
        return Err(Failure::unsupported(
            "Access points are not supported as a copy source.",
        ));
    }
    Ok(())
}
pub fn source(path: &str, version: Option<String>) -> Result<Source, Failure> {
    let (bucket, key) = path
        .strip_prefix('/')
        .unwrap_or(path)
        .split_once('/')
        .ok_or_else(invalid)?;
    if !valid_name(bucket)
        || key.is_empty()
        || key.len() > 1024
        || !objects::valid(key)
        || version
            .as_ref()
            .is_some_and(|v| v.is_empty() || v.len() > 128 || !objects::valid(v))
    {
        return Err(invalid());
    }
    Ok(Source {
        bucket: bucket.into(),
        key: key.into(),
        version: version.unwrap_or_default(),
    })
}
pub fn algorithm(name: &str) -> Result<Option<Algorithm>, Failure> {
    if name.is_empty() {
        return Ok(None);
    }
    Algorithm::ALL
        .into_iter()
        .find(|a| a.name() == name)
        .map(Some)
        .ok_or_else(|| {
            Failure::unsupported(
                "Unsupported checksum algorithm: use CRC32, CRC32C, CRC64NVME, SHA1 or SHA256.",
            )
        })
}
pub struct Conditions {
    pub matches: Option<alloc::vec::Vec<u8>>,
    pub none: Option<alloc::vec::Vec<u8>>,
    pub modified: Option<i64>,
    pub unmodified: Option<i64>,
}
impl Conditions {
    pub fn check(&self, etag: &str, saved: i64) -> Result<(), Failure> {
        let positive = self.matches.as_ref().map_or_else(
            || self.unmodified.is_none_or(|t| saved <= t),
            |v| objects::matches(v, etag),
        );
        let negative = self.none.as_ref().map_or_else(
            || self.modified.is_none_or(|t| saved > t),
            |v| !objects::matches(v, etag),
        );
        if !positive || !negative {
            return Err(Failure::new(
                "PreconditionFailed",
                "At least one of the copy source preconditions did not hold.",
            ));
        }
        Ok(())
    }
}
impl Source {
    pub fn marker(&self) -> Failure {
        if self.version.is_empty() {
            Failure::new(
                "NoSuchKey",
                "The current version of the copy source is a delete marker.",
            )
        } else {
            Failure::new(
                "InvalidRequest",
                "The source of a copy request may not specifically refer to a delete marker by version id.",
            )
        }
    }
    pub fn destination(
        &self,
        bucket: &str,
        key: &str,
        replace: bool,
        class: &str,
    ) -> Result<(), Failure> {
        if self.bucket == bucket
            && self.key == key
            && self.version.is_empty()
            && !replace
            && class.is_empty()
        {
            return Err(Failure::new(
                "InvalidRequest",
                "This copy request is illegal because it is trying to copy an object to itself without changing the object's metadata, storage class, website redirect location or encryption attributes.",
            ));
        }
        Ok(())
    }
}
