//! DeleteObjects validates the complete request before asking who can
//! delete each object. No bucket state participates in that decision.
use super::{
    Failure,
    attributes::{self, Algorithm},
    objects,
};
use crate::{policy::Decision, store::MAX_OBJECT_BYTES};
use alloc::{format, string::String, vec::Vec};

pub const MAX_RECORDS: usize = 1000;
pub const MAX_TEXT: usize = 1024;

pub fn body<'a>(size: usize, header: impl Fn(&str) -> &'a [u8]) -> Result<(), Failure> {
    if size > MAX_OBJECT_BYTES {
        return Err(Failure::new(
            "MalformedXML",
            "The Delete document exceeds 8 MiB.",
        ));
    }
    if header("content-md5").is_empty()
        && !Algorithm::ALL
            .iter()
            .any(|a| !header(a.header()).is_empty())
    {
        return Err(Failure::new(
            "InvalidRequest",
            "Missing required header for this request: Content-MD5 OR x-amz-checksum-*",
        ));
    }
    attributes::declared(header)?;
    Ok(())
}

#[derive(Default, Debug)]
pub struct Record {
    pub key: Option<String>,
    pub version: Option<String>,
    pub etag: bool,
    pub modified: bool,
    pub size: bool,
}

#[derive(Debug)]
pub struct Object {
    pub key: String,
    pub version: String,
}

pub fn malformed() -> Failure {
    Failure::new(
        "MalformedXML",
        "Expected Delete with Object elements and their supported members only.",
    )
}

fn printable(s: &str) -> bool {
    !s.is_empty()
        && s.chars()
            .all(|c| c >= ' ' && !matches!(c, '\u{fffe}' | '\u{ffff}'))
}

pub fn validate(records: Vec<Record>, quiet: &str) -> Result<(Vec<Object>, bool), Failure> {
    let quiet = match quiet {
        "true" => true,
        "" | "false" => false,
        _ => return Err(Failure::new("MalformedXML", "Quiet must be true or false.")),
    };
    if records.is_empty() {
        return Err(Failure::new(
            "MalformedXML",
            "Delete needs 1–1000 Object elements.",
        ));
    }
    let mut objects = Vec::with_capacity(records.len());
    for record in records {
        for (field, present) in [
            ("ETag", record.etag),
            ("LastModifiedTime", record.modified),
            ("Size", record.size),
        ] {
            if present {
                return Err(Failure::unsupported(format!(
                    "Conditional DELETE is unsupported: {field}"
                )));
            }
        }
        let key = record.key.unwrap_or_default();
        if !printable(&key) || key.len() > MAX_TEXT {
            return Err(Failure::new(
                "InvalidArgument",
                "Object keys must be valid printable UTF-8, at most 1024 bytes.",
            ));
        }
        if record
            .version
            .as_ref()
            .is_some_and(|v| !printable(v) || v.len() > 128)
        {
            return Err(Failure::new(
                "InvalidArgument",
                "VersionId must be printable UTF-8, 1–128 bytes.",
            ));
        }
        objects.push(Object {
            key,
            version: record.version.unwrap_or_default(),
        });
    }
    Ok((objects, quiet))
}

pub struct Plan {
    pub summary: Decision,
    pub allowed: Vec<Object>,
    pub errors: Vec<(Object, Failure)>,
}

pub fn authorize(
    bucket: &str,
    objects: Vec<Object>,
    decide: impl Fn(&str, &str) -> Decision,
) -> Plan {
    let mut plan = Plan {
        summary: Decision::Allowed,
        allowed: Vec::new(),
        errors: Vec::new(),
    };
    for object in objects {
        let (action, arn) =
            objects::permission("DELETE", bucket, &object.key, !object.version.is_empty());
        let decision = decide(action, &arn);
        if decision == Decision::Allowed {
            plan.allowed.push(object);
        } else {
            // Go reports the last denial even if later records are allowed.
            plan.summary = decision;
            plan.errors
                .push((object, Failure::new("AccessDenied", "Access Denied")));
        }
    }
    plan
}
