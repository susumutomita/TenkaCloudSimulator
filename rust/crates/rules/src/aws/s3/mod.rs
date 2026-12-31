//! S3 bucket decisions. The adapter supplies decoded request fields and
//! reads the relevant rows under a single write transaction.
pub mod attributes;
pub mod batch;
pub mod config;
pub mod copy;
pub mod lifecycle;
pub mod listing;
pub mod multipart;
pub mod objects;
pub mod public_access;
pub mod sdk;
pub mod versioning;
pub mod versions;
use crate::{aws::REGIONS, policy::Decision, store};
use alloc::{borrow::Cow, collections::BTreeMap, format, string::String, vec::Vec};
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

pub use crate::aws::MAX_QUERY_FIELDS;

pub fn multipart(name: &str) -> bool {
    matches!(
        name,
        "uploads"
            | "uploadId"
            | "partNumber"
            | "max-parts"
            | "part-number-marker"
            | "max-uploads"
            | "upload-id-marker"
    )
}

pub fn subresource(name: &str) -> bool {
    multipart(name)
        || matches!(
            name,
            "versioning"
                | "publicAccessBlock"
                | "versions"
                | "tagging"
                | "default-storage-class"
                | "lifecycle"
                | "location"
        )
}

/// Extracted values only. A malformed nonempty Authorization header is
/// represented by an empty credential, distinct from an unsigned request.
#[derive(Default)]
pub struct Preflight<'a> {
    pub credential: Option<&'a str>,
    pub session_token: bool,
    pub encodings: Vec<&'a str>,
    pub payload_hash: &'a [u8],
    pub if_match: bool,
    pub if_none_match: bool,
}

/// These rejections precede IAM evaluation, so they carry no IAM decision.
pub fn preflight(
    op: Operation,
    params: &[(String, String)],
    input: &Preflight<'_>,
) -> Result<Vec<String>, Failure> {
    common(op == Operation::Delete, params, input)
}
pub fn common(
    deleting: bool,
    params: &[(String, String)],
    input: &Preflight<'_>,
) -> Result<Vec<String>, Failure> {
    if input
        .credential
        .is_some_and(|key| !key.starts_with("TCSIM"))
    {
        return Err(Failure::new(
            "AccessDenied",
            "Use simulator-only TCSIM credentials. AWS signature verification and sessions are unsupported.",
        ));
    }
    if input.session_token
        || params
            .iter()
            .find(|(k, _)| k == "X-Amz-Credential")
            .is_some_and(|(_, v)| !v.is_empty())
    {
        return Err(Failure::unsupported(
            "Session tokens and presigned requests are not supported.",
        ));
    }
    // Check duplicates at their first occurrence without repeatedly scanning
    // the whole query. Keep the input order for subsequent selector errors.
    let mut counts = BTreeMap::new();
    for (key, _) in params {
        *counts.entry(key).or_insert(0usize) += 1;
    }
    let mut keys = Vec::with_capacity(params.len());
    for (key, _) in params {
        if counts[key] != 1 {
            return Err(Failure::new(
                "InvalidArgument",
                "Duplicate query parameters are unsupported.",
            ));
        }
        query_key(key)?;
        keys.push(key.clone());
    }
    if input
        .encodings
        .iter()
        .any(|v| v.eq_ignore_ascii_case("aws-chunked"))
        || input.payload_hash.starts_with(b"STREAMING-")
    {
        return Err(Failure::unsupported(
            "Streaming signatures are not supported. Use a buffered body and optional checksums.",
        ));
    }
    if deleting && (input.if_match || input.if_none_match) {
        return Err(Failure::unsupported("Conditional DELETE is unsupported."));
    }
    Ok(keys)
}

/// After IAM, check named options in Go's fixed order before considering
/// other x-amz headers. Each lower-case name carries its first value.
pub fn options(headers: &[(&str, &[u8])], keys: &[String]) -> Result<(), Failure> {
    request_options(headers, keys, "", false)
}
pub fn request_options(
    headers: &[(&str, &[u8])],
    keys: &[String],
    object_method: &str,
    class_ok: bool,
) -> Result<(), Failure> {
    for name in [
        "x-amz-expected-bucket-owner",
        "x-amz-request-payer",
        "x-amz-optional-object-attributes",
        "x-amz-acl",
        "x-amz-server-side-encryption",
        "x-amz-tagging",
    ] {
        if headers
            .iter()
            .any(|(key, value)| *key == name && !value.is_empty())
        {
            return Err(Failure::unsupported(format!("Unsupported option: {name}")));
        }
    }
    let multipart = keys.iter().any(|key| multipart(key));
    for &(name, _) in headers {
        if (object_method == "CREATE"
            && (name.starts_with("x-amz-meta-")
                || matches!(name, "x-amz-checksum-algorithm" | "x-amz-checksum-type")
                || name == "x-amz-storage-class" && class_ok))
            || (object_method == "PART" && supported_header(name, false))
            || (object_method == "COMPLETE"
                && (matches!(name, "x-amz-mp-object-size" | "x-amz-checksum-type")
                    || name != "x-amz-sdk-checksum-algorithm" && supported_header(name, false)))
        {
            continue;
        }
        if object_method == "COPY"
            && matches!(
                name,
                "x-amz-checksum-algorithm"
                    | "x-amz-copy-source"
                    | "x-amz-copy-source-if-match"
                    | "x-amz-copy-source-if-none-match"
                    | "x-amz-copy-source-if-modified-since"
                    | "x-amz-copy-source-if-unmodified-since"
                    | "x-amz-metadata-directive"
            )
        {
            continue;
        }
        if matches!(object_method, "PUT" | "COPY") && name.starts_with("x-amz-meta-")
            || matches!(object_method, "GET" | "HEAD") && name == "x-amz-checksum-mode"
        {
            continue;
        }
        if name == "x-amz-storage-class" {
            if matches!(object_method, "PUT" | "COPY")
                && class_ok
                && keys.iter().all(|key| key == "x-id")
            {
                continue;
            }
            return Err(Failure::unsupported(
                "Unsupported option: x-amz-storage-class",
            ));
        }
        if !supported_header(name, multipart || object_method == "COPY") {
            let mut canonical = name.as_bytes().to_vec();
            for part in canonical.split_mut(|b| *b == b'-') {
                if let Some(first) = part.first_mut() {
                    first.make_ascii_uppercase()
                }
            }
            return Err(Failure::unsupported(format!(
                "Unsupported header: {}",
                String::from_utf8_lossy(&canonical)
            )));
        }
    }
    Ok(())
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

fn supported_header(header: &str, multipart: bool) -> bool {
    !header.starts_with("x-amz-")
        || matches!(
            header,
            "x-amz-date" | "x-amz-content-sha256" | "x-amz-user-agent"
        )
        || !multipart
            && matches!(
                header,
                "x-amz-sdk-checksum-algorithm"
                    | "x-amz-checksum-sha1"
                    | "x-amz-checksum-sha256"
                    | "x-amz-checksum-crc32"
                    | "x-amz-checksum-crc32c"
                    | "x-amz-checksum-crc64nvme"
            )
}

pub fn collection(name: &str, params: &[(String, String)], batch: bool) -> Result<(), Failure> {
    if !valid_name(name) {
        return Err(Failure::new(
            "InvalidBucketName",
            "Use a DNS-compatible bucket name of 3–63 characters.",
        ));
    }
    if params.iter().any(|(k, _)| k == "delete") {
        if !batch
            || params
                .iter()
                .any(|(k, v)| k != "x-id" && (k != "delete" || !v.is_empty()))
        {
            return Err(Failure::new(
                "InvalidArgument",
                "Use POST with an empty delete query and no other selector.",
            ));
        }
    } else if params
        .iter()
        .any(|(k, _)| matches!(k.as_str(), "versionId" | "key-marker" | "version-id-marker"))
    {
        return Err(Failure::new(
            "InvalidArgument",
            "Version cursors require ListObjectVersions.",
        ));
    }
    Ok(())
}

pub fn multipart_permission(
    method: &str,
    bucket: &str,
    key: &str,
    keys: &[String],
) -> (&'static str, String) {
    if key.is_empty() {
        let action = configuration_permission(method, keys);
        return (action, format!("arn:aws:s3:::{bucket}"));
    }
    let action = match method {
        "GET" => "s3:ListMultipartUploadParts",
        "DELETE" => "s3:AbortMultipartUpload",
        _ => "s3:PutObject",
    };
    (action, format!("arn:aws:s3:::{bucket}/{key}"))
}

pub fn multipart_options(
    method: &str,
    bucket: &str,
    key: &str,
    params: &[(String, String)],
    keys: &[String],
    headers: &[(&str, &[u8])],
    valid: (bool, bool),
) -> Result<(), Failure> {
    let kind = match method {
        _ if key.is_empty() => "",
        "POST" if keys.iter().any(|k| k == "uploads") => "CREATE",
        "POST" if keys.iter().any(|k| k == "uploadId") => "COMPLETE",
        "PUT" => "PART",
        _ => "",
    };
    let class_ok = valid.0
        && params
            .iter()
            .all(|(k, v)| k == "x-id" || k == "uploads" && v.is_empty());
    request_options(headers, keys, kind, class_ok)?;
    if key.is_empty() {
        if !valid_name(bucket) {
            return Err(Failure::new(
                "InvalidBucketName",
                "Use a DNS-compatible bucket name of 3–63 characters.",
            ));
        }
    } else {
        objects::validate(method, bucket, key, &[], valid.1, true)?;
    }
    Ok(())
}

pub fn configuration_permission(method: &str, keys: &[String]) -> &'static str {
    let has = |key: &str| keys.iter().any(|k| k == key);
    if has("uploads") {
        "s3:ListBucketMultipartUploads"
    } else if has("tagging") {
        if method == "GET" {
            "s3:GetBucketTagging"
        } else {
            "s3:PutBucketTagging"
        }
    } else if has("versions") {
        "s3:ListBucketVersions"
    } else if has("versioning") {
        if method == "PUT" {
            "s3:PutBucketVersioning"
        } else {
            "s3:GetBucketVersioning"
        }
    } else if has("publicAccessBlock") {
        public_access::permission(method)
    } else if has("default-storage-class") {
        if method == "GET" {
            "s3:GetBucketDefaultStorageClass"
        } else {
            "s3:PutBucketDefaultStorageClass"
        }
    } else if has("lifecycle") {
        lifecycle::permission(method)
    } else if has("location") {
        "s3:GetBucketLocation"
    } else {
        match method {
            "PUT" => "s3:CreateBucket",
            "DELETE" => "s3:DeleteBucket",
            _ => "s3:ListBucket",
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::vec;

    #[test]
    fn preflight_rejects_in_protocol_order() {
        let mut request = Preflight {
            credential: Some(""),
            session_token: true,
            encodings: vec!["gzip", "AWS-Chunked"],
            if_none_match: true,
            ..Default::default()
        };
        let duplicate = [("x-id".into(), "a".into()), ("x-id".into(), "b".into())];
        let check = |input: &Preflight<'_>, params: &[(String, String)]| {
            preflight(Operation::Delete, params, input).unwrap_err()
        };
        assert_eq!(check(&request, &duplicate).code, "AccessDenied");
        request.credential = Some("TCSIM");
        let denied = check(&request, &duplicate);
        assert!(denied.message.starts_with("Session tokens"));
        request.session_token = false;
        assert_eq!(
            check(&request, &[("X-Amz-Credential".into(), "key".into())]),
            denied
        );
        assert_eq!(check(&request, &duplicate).code, "InvalidArgument");
        assert_eq!(
            check(&request, &[("bad".into(), "".into())]).message,
            "Unsupported S3 query: bad"
        );
        let streaming = check(&request, &[]);
        assert!(streaming.message.starts_with("Streaming signatures"));
        request.encodings.clear();
        request.payload_hash = b"STREAMING-UNSIGNED-PAYLOAD";
        assert_eq!(check(&request, &[]), streaming);
        request.payload_hash = b"";
        assert_eq!(
            check(&request, &[]).message,
            "Conditional DELETE is unsupported."
        );
        assert!(preflight(Operation::Create, &[], &request).is_ok());
    }

    #[test]
    fn named_options_precede_header_allowlist() {
        let failed = |headers: &[(&str, &[u8])]| options(headers, &[]).unwrap_err().message;
        assert_eq!(
            failed(&[
                ("x-amz-unknown", b"x"),
                ("x-amz-tagging", b"a"),
                ("x-amz-acl", b"b")
            ]),
            "Unsupported option: x-amz-acl"
        );
        assert_eq!(
            failed(&[("x-amz-storage-class", b"")]),
            "Unsupported option: x-amz-storage-class"
        );
        assert_eq!(
            failed(&[("x-amz-acl", b"")]),
            "Unsupported header: X-Amz-Acl"
        );
        assert!(
            options(
                &[
                    ("x-amz-date", b""),
                    ("x-amz-checksum-crc32", b""),
                    ("accept", b"")
                ],
                &[]
            )
            .is_ok()
        );
    }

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
