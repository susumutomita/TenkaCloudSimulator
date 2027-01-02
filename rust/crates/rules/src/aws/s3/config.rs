//! Default storage class and bucket tagging admission.
use super::{Failure, attributes::Algorithm, valid_name};
use alloc::{collections::BTreeSet, format, string::String};
use serde::Serialize;

#[cfg(test)]
mod tests;
mod unicode;

pub const TAG_LIMIT: usize = 64 << 10;
pub const CLASS_LIMIT: usize = 4096;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Operation {
    GetClass,
    PutClass,
    GetTags,
    PutTags,
    DeleteTags,
}

pub fn operation(
    bucket: &str,
    method: &str,
    params: &[(String, String)],
) -> Result<Operation, Failure> {
    if !valid_name(bucket) {
        return Err(Failure::new(
            "InvalidBucketName",
            "Use a DNS-compatible bucket name of 3–63 characters.",
        ));
    }
    // Go validates mixed selectors in this order, independent of the order
    // the query parameters arrived in or which IAM permission was checked.
    if params.iter().any(|(key, _)| key == "delete") {
        return Err(Failure::new(
            "InvalidArgument",
            "Use POST with an empty delete query and no other selector.",
        ));
    }
    let selector = [
        "versioning",
        "publicAccessBlock",
        "versions",
        "tagging",
        "default-storage-class",
    ]
    .into_iter()
    .find_map(|candidate| params.iter().find(|(k, _)| k == candidate));
    let Some((kind, value)) = selector else {
        return Err(Failure::new("InvalidArgument", "Missing bucket selector."));
    };
    if let Some((other, _)) = params.iter().find(|(k, _)| {
        k != kind
            && k != "x-id"
            && !(kind == "versions"
                && matches!(
                    k.as_str(),
                    "prefix"
                        | "delimiter"
                        | "max-keys"
                        | "encoding-type"
                        | "key-marker"
                        | "version-id-marker"
                ))
    }) {
        return Err(Failure::new(
            "InvalidArgument",
            format!("Incompatible bucket query: {other}"),
        ));
    }
    if !value.is_empty() {
        return Err(Failure::new(
            "InvalidArgument",
            "Bucket subresource must not have a value.",
        ));
    }
    match (kind.as_str(), method) {
        ("tagging", "GET") => Ok(Operation::GetTags),
        ("tagging", "PUT") => Ok(Operation::PutTags),
        ("tagging", "DELETE") => Ok(Operation::DeleteTags),
        ("tagging", _) => Err(Failure::new(
            "MethodNotAllowed",
            "Use GET, PUT or DELETE for bucket tags.",
        )),
        ("default-storage-class", "GET") => Ok(Operation::GetClass),
        ("default-storage-class", "PUT") => Ok(Operation::PutClass),
        _ => Err(Failure::new(
            "MethodNotAllowed",
            "Unsupported bucket configuration method.",
        )),
    }
}

impl Operation {
    pub fn size(self, n: usize) -> Result<(), Failure> {
        match self {
            Self::PutClass if n > CLASS_LIMIT => {
                Err(Failure::new("MalformedXML", "Configuration exceeds 4 KiB."))
            }
            Self::PutTags if n > TAG_LIMIT => {
                Err(Failure::new("MalformedXML", "Tagging exceeds 64 KiB."))
            }
            _ => Ok(()),
        }
    }

    // Configuration accepts multiple independently verified checksum fields.
    pub fn require_checksum<'a>(self, header: impl Fn(&str) -> &'a [u8]) -> Result<(), Failure> {
        if !header("content-md5").is_empty()
            || Algorithm::ALL
                .iter()
                .any(|a| !header(a.header()).is_empty())
        {
            return Ok(());
        }
        Err(Failure::new(
            "InvalidRequest",
            if self == Self::PutTags {
                "Provide a supported checksum for bucket tagging."
            } else {
                "Provide a supported checksum for the default storage class configuration."
            },
        ))
    }
}

pub fn class(value: &str) -> Result<&'static str, Failure> {
    match value {
        "STANDARD" => Ok("STANDARD"),
        "INTELLIGENT_TIERING" => Ok("INTELLIGENT_TIERING"),
        _ => Err(Failure::new(
            "InvalidStorageClass",
            "DefaultStorageClass must be STANDARD or INTELLIGENT_TIERING.",
        )),
    }
}

#[derive(Debug, Serialize, PartialEq, Eq)]
#[serde(rename_all = "PascalCase")]
pub struct Tag {
    pub key: String,
    pub value: String,
}

fn valid(value: &str) -> bool {
    value
        .chars()
        .all(|c| unicode::permitted(c) || "_.:/=+-@".contains(c))
}

pub fn validate(tags: &[Tag]) -> Result<(), Failure> {
    if tags.len() > 50 {
        return Err(Failure::new(
            "InvalidTag",
            "A bucket supports at most 50 user tags.",
        ));
    }
    let mut seen = BTreeSet::new();
    for tag in tags {
        if !seen.insert(&tag.key)
            || !(1..=128).contains(&tag.key.chars().count())
            || tag.value.chars().count() > 256
            || !valid(&tag.key)
            || !valid(&tag.value)
            || tag
                .key
                .as_bytes()
                .get(..4)
                .is_some_and(|s| s.eq_ignore_ascii_case(b"aws:"))
        {
            return Err(Failure::new(
                "InvalidTag",
                "Tag keys must be unique, 1–128 Unicode characters; values up to 256. Use letters, numbers, spaces or _.:/=+-@; aws: is reserved.",
            ));
        }
    }
    Ok(())
}

pub fn stored(tags: &[Tag]) -> Result<(), Failure> {
    if tags.is_empty() || validate(tags).is_err() {
        return Err(invalid_state());
    }
    Ok(())
}

pub fn invalid_state() -> Failure {
    Failure::new("InternalError", "Bucket tag state could not be read.")
}
