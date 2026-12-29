//! S3 bucket decisions. The adapter supplies decoded request fields and
//! reads the relevant rows under a single write transaction.
use crate::{aws::REGIONS, policy::Decision, store};
use alloc::{borrow::Cow, format, string::String};
use core::net::Ipv4Addr;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Operation {
    List,
    Create,
    Delete,
}

#[derive(Debug, PartialEq, Eq)]
pub struct Failure {
    pub code: &'static str,
    pub message: Cow<'static, str>,
}

impl Failure {
    pub fn new(code: &'static str, message: impl Into<Cow<'static, str>>) -> Self {
        Self {
            code,
            message: message.into(),
        }
    }

    pub fn unsupported(message: impl Into<Cow<'static, str>>) -> Self {
        Self::new("NotImplemented", message)
    }
}

impl From<store::Error> for Failure {
    fn from(error: store::Error) -> Self {
        Self::new(error.code, error.message)
    }
}

pub fn valid_name(name: &str) -> bool {
    (3..=63).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'-' | b'.'))
        && !name.starts_with(['-', '.'])
        && !name.ends_with(['-', '.'])
        && name.parse::<Ipv4Addr>().is_err()
        && !["..", ".-", "-."].iter().any(|part| name.contains(part))
        && !name.starts_with("xn--")
        && !name.ends_with("-s3alias")
        && !name.ends_with("--ol-s3")
}

pub fn region(location: &str) -> Result<(), Failure> {
    if location.is_empty() {
        return Err(Failure::new(
            "MalformedXML",
            "Expected a CreateBucketConfiguration with LocationConstraint.",
        ));
    }
    if !REGIONS.contains(&location) {
        return Err(Failure::new(
            "InvalidLocationConstraint",
            "This simulator supports us-east-1, us-west-2, ap-northeast-1 and eu-west-1.",
        ));
    }
    Ok(())
}

pub fn empty(occupied: bool) -> Result<(), Failure> {
    if occupied {
        return Err(Failure::new(
            "BucketNotEmpty",
            "Delete all objects, versions, delete markers and abort multipart uploads first.",
        ));
    }
    Ok(())
}

pub fn subresource(name: &str) -> bool {
    matches!(
        name,
        "uploads"
            | "uploadId"
            | "partNumber"
            | "max-parts"
            | "part-number-marker"
            | "max-uploads"
            | "upload-id-marker"
            | "versioning"
            | "publicAccessBlock"
            | "versions"
            | "tagging"
            | "default-storage-class"
            | "lifecycle"
            | "location"
    )
}

pub fn query_key(name: &str) -> Result<(), Failure> {
    if subresource(name)
        || matches!(
            name,
            "list-type"
                | "marker"
                | "delete"
                | "prefix"
                | "delimiter"
                | "max-keys"
                | "continuation-token"
                | "start-after"
                | "encoding-type"
                | "x-id"
                | "versionId"
                | "key-marker"
                | "version-id-marker"
        )
    {
        return Ok(());
    }
    Err(Failure::unsupported(format!(
        "Unsupported S3 query: {name}"
    )))
}

impl Operation {
    pub fn permission(self, name: &str) -> (&'static str, String) {
        let action = match self {
            Self::List => return ("s3:ListAllMyBuckets", "*".into()),
            Self::Create => "s3:CreateBucket",
            Self::Delete => "s3:DeleteBucket",
        };
        (action, format!("arn:aws:s3:::{name}"))
    }

    pub fn check(self, name: &str, keys: &[String]) -> Result<(), Failure> {
        if self != Self::List {
            if !valid_name(name) {
                return Err(Failure::new(
                    "InvalidBucketName",
                    "Use a DNS-compatible bucket name of 3–63 characters.",
                ));
            }
            if keys.iter().any(|k| k == "delete") {
                return Err(Failure::new(
                    "InvalidArgument",
                    "Use POST with an empty delete query and no other selector.",
                ));
            }
            if keys
                .iter()
                .any(|k| matches!(k.as_str(), "versionId" | "key-marker" | "version-id-marker"))
            {
                return Err(Failure::new(
                    "InvalidArgument",
                    "Version cursors require ListObjectVersions.",
                ));
            }
        }
        if let Some(key) = keys.iter().find(|key| *key != "x-id") {
            let kind = if self == Self::List {
                "ListBuckets"
            } else {
                "bucket"
            };
            return Err(Failure::unsupported(format!(
                "Unsupported {kind} query: {key}"
            )));
        }
        Ok(())
    }
}

pub fn authorize(decision: Decision, principal: &str, action: &str) -> Result<(), Failure> {
    if decision == Decision::Allowed {
        return Ok(());
    }
    Err(Failure::new(
        "AccessDenied",
        format!(
            "IAM evaluation: {} for {principal} ({action}).",
            decision.as_str()
        ),
    ))
}

pub fn supported_header(header: &str) -> bool {
    !header.starts_with("x-amz-")
        || matches!(
            header,
            "x-amz-date"
                | "x-amz-content-sha256"
                | "x-amz-user-agent"
                | "x-amz-sdk-checksum-algorithm"
                | "x-amz-checksum-sha1"
                | "x-amz-checksum-sha256"
                | "x-amz-checksum-crc32"
                | "x-amz-checksum-crc32c"
                | "x-amz-checksum-crc64nvme"
        )
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn bucket_names() {
        for name in ["a.b", "0-0", "a--b.c", "010.0.0.1", &"x".repeat(63)] {
            assert!(valid_name(name), "{name}")
        }
        for name in [
            "a",
            "-ab",
            "ab.",
            "A12",
            "a_b",
            "127.0.0.1",
            "x.-y",
            "x-.y",
            "x..y",
            "xn--name",
            "b-s3alias",
            "b--ol-s3",
            &"x".repeat(64),
        ] {
            assert!(!valid_name(name), "{name}")
        }
    }
}
