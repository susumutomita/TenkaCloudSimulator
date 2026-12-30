use super::Error;
use crate::buckets::valid_name;
use alloc::{collections::BTreeMap, string::String, vec::Vec};

pub type Query = BTreeMap<String, Vec<u8>>;

/// The adapter has already checked canonical escaping and query uniqueness.
pub struct Target<'a> {
    pub method: &'a str,
    pub path: &'a [u8],
    pub query: &'a Query,
    pub copy: bool,
}

fn plain(bucket: &str) -> bool {
    let alnum = |c: u8| c.is_ascii_lowercase() || c.is_ascii_digit();
    bucket.is_empty()
        || (3..=63).contains(&bucket.len())
            && alnum(bucket.as_bytes()[0])
            && alnum(bucket.as_bytes()[bucket.len() - 1])
            && bucket.bytes().all(|c| alnum(c) || c == b'.' || c == b'-')
}

impl Target<'_> {
    fn exact(&self, action: &str, fields: usize) -> bool {
        match self.query.get("x-id") {
            Some(id) => self.query.len() == fields + 1 && id == action.as_bytes(),
            None => self.query.len() == fields,
        }
    }

    fn transfer(&self, bucket: &str, key: Option<&[u8]>) -> bool {
        let q = self.query;
        if self.copy || !valid_name(bucket) {
            return false;
        }
        if let Some(value) = q.get("encryption") {
            return self.method == "GET"
                && key.is_none()
                && value.is_empty()
                && self.exact("GetBucketEncryption", 1);
        }
        if key.is_none_or(|k| k.is_empty() || k.len() > 1024) {
            return false;
        }
        if let Some(value) = q.get("uploads") {
            return self.method == "POST"
                && value.is_empty()
                && self.exact("CreateMultipartUpload", 1);
        }
        let Some(id) = q.get("uploadId").and_then(|v| core::str::from_utf8(v).ok()) else {
            return false;
        };
        if id.is_empty()
            || id
                .chars()
                .any(|c| c < ' ' || matches!(c, '\u{fffe}' | '\u{ffff}'))
        {
            return false;
        }
        match self.method {
            "PUT" => {
                q.get("partNumber").is_some_and(|n| {
                    !n.starts_with(b"0")
                        && n.iter().all(u8::is_ascii_digit)
                        && core::str::from_utf8(n)
                            .ok()
                            .and_then(|s| s.parse::<u16>().ok())
                            .is_some_and(|i| (1..=10000).contains(&i))
                }) && self.exact("UploadPart", 2)
            }
            "POST" => self.exact("CompleteMultipartUpload", 1),
            "DELETE" => self.exact("AbortMultipartUpload", 1),
            _ => false,
        }
    }

    pub fn admit(&self) -> Result<(), Error> {
        let path = self.path.strip_prefix(b"/").ok_or(Error::Unrouted)?;
        if self.path.windows(2).any(|v| v == b"//")
            || path.split(|&c| c == b'/').any(|s| s == b"." || s == b"..")
        {
            return Err(Error::Unrouted);
        }
        let mut parts = path.splitn(2, |&b| b == b'/');
        let bucket =
            core::str::from_utf8(parts.next().unwrap_or_default()).map_err(|_| Error::Unrouted)?;
        let key = parts.next();
        if !plain(bucket) {
            return Err(Error::Unrouted);
        }
        let q = self.query;
        if ["encryption", "uploads", "uploadId", "partNumber"]
            .iter()
            .any(|k| q.contains_key(*k))
        {
            return self
                .transfer(bucket, key)
                .then_some(())
                .ok_or(Error::Unrouted);
        }
        if !matches!(self.method, "GET" | "PUT" | "HEAD" | "DELETE") {
            return Err(Error::Unrouted);
        }
        for name in ["publicAccessBlock", "lifecycle"] {
            if let Some(value) = q.get(name) {
                let action = match (name, self.method) {
                    ("publicAccessBlock", "GET") => "GetPublicAccessBlock",
                    ("publicAccessBlock", "PUT") => "PutPublicAccessBlock",
                    ("publicAccessBlock", "DELETE") => "DeletePublicAccessBlock",
                    ("lifecycle", "GET") => "GetBucketLifecycleConfiguration",
                    ("lifecycle", "PUT") => "PutBucketLifecycleConfiguration",
                    ("lifecycle", "DELETE") => "DeleteBucketLifecycle",
                    _ => return Err(Error::Unrouted),
                };
                return (valid_name(bucket)
                    && key.is_none_or(<[u8]>::is_empty)
                    && value.is_empty()
                    && self.exact(action, 1))
                .then_some(())
                .ok_or(Error::Unrouted);
            }
        }
        if !q.keys().all(|k| {
            matches!(
                k.as_str(),
                "x-id"
                    | "versionId"
                    | "versioning"
                    | "versions"
                    | "location"
                    | "list-type"
                    | "prefix"
                    | "max-keys"
                    | "delimiter"
                    | "continuation-token"
                    | "encoding-type"
                    | "start-after"
                    | "key-marker"
                    | "version-id-marker"
                    | "max-buckets"
                    | "bucket-region"
                    | "tagging"
            )
        }) {
            return Err(Error::Unrouted);
        }
        Ok(())
    }
}
