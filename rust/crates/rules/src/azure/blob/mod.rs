//! Names, limits and revisions of Azure Blob Storage. The adapter reads the
//! rows, hashes the bytes and parses the headers.
use super::{Refusal, refuse};
use alloc::{collections::BTreeMap, string::String};

mod read;
pub use read::*;

pub const MAX_BLOB_BYTES: usize = 8 << 20;
pub const MAX_STORED_BYTES: i64 = 64 << 20;
pub const MAX_CONTAINERS: i64 = 1000;
pub const MAX_BLOBS: i64 = 10000;
pub const MAX_METADATA_BYTES: usize = 8 << 10;
pub const MAX_METADATA_FIELDS: usize = 32;
pub const MAX_LISTING_BYTES: usize = 16 << 20;
/// The greatest page of a listing, and the one without maxresults.
pub const MAX_PAGE: i64 = 1000;

pub const NO_CONTAINER: Refusal = refuse(
    404,
    "ContainerNotFound",
    "The specified container does not exist.",
);
pub const NO_BLOB: Refusal = refuse(404, "BlobNotFound", "The specified blob does not exist.");
pub const BODY_SIZE: Refusal = refuse(
    413,
    "RequestBodyTooLarge",
    "Body exceeds the local operation limit.",
);
pub const LISTING_SIZE: Refusal = refuse(
    413,
    "SimulatorResponseTooLarge",
    "Use a smaller maxresults value.",
);

pub fn container_name(name: &str) -> bool {
    super::resource_name(name)
}

pub fn blob_name(name: &str) -> bool {
    !name.is_empty()
        && name.chars().count() <= 1024
        && name.matches('/').count() < 254
        && !name
            .chars()
            .any(|c| c.is_control() || matches!(c, '\u{fffe}' | '\u{ffff}'))
}

pub fn stored_tag(tag: &str) -> bool {
    let Some(hex) = tag.strip_prefix("\"0x").and_then(|s| s.strip_suffix('"')) else {
        return false;
    };
    hex.len() == 32 && hex.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'))
}

pub fn content_type(value: &str) -> bool {
    value.len() <= 256 && !value.trim().is_empty() && !value.bytes().any(|b| b < 0x20 || b == 0x7f)
}

/// Bounds checked before reading a stored blob body. Dates, metadata and
/// the stored digest are verified separately in the same transaction.
pub fn stored_properties(name: &str, tag: &str, media: &str, length: i64) -> bool {
    (0..=MAX_BLOB_BYTES as i64).contains(&length)
        && stored_tag(tag)
        && blob_name(name)
        && content_type(media)
}

/// The metadata under names in lower case, which are the same name to HTTP.
pub fn metadata(fields: &BTreeMap<String, String>) -> Result<BTreeMap<String, String>, Refusal> {
    const fn invalid(text: &'static str) -> Refusal {
        refuse(400, "InvalidMetadata", text)
    }
    if fields.len() > MAX_METADATA_FIELDS {
        return Err(refuse(
            400,
            "MetadataTooLarge",
            "Local metadata field limit exceeded.",
        ));
    }
    let mut out = BTreeMap::new();
    for (name, value) in fields {
        if name.len() > 128
            || !name.starts_with(|c: char| c.is_ascii_alphabetic() || c == '_')
            || !name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
        {
            return Err(invalid("Invalid metadata name."));
        }
        if !value.bytes().all(|b| (0x20..=0x7e).contains(&b)) {
            return Err(invalid("Metadata values require visible ASCII."));
        }
        if out
            .insert(name.to_ascii_lowercase(), value.clone())
            .is_some()
        {
            return Err(invalid("Duplicate metadata name."));
        }
    }
    Ok(out)
}

pub fn encoded_metadata(bytes: usize) -> Result<(), Refusal> {
    if bytes > MAX_METADATA_BYTES {
        return Err(refuse(
            400,
            "MetadataTooLarge",
            "Local encoded metadata limit exceeded.",
        ));
    }
    Ok(())
}

/// Whether a new container fits, of all accounts of the state file.
pub fn create_container(containers: i64, exists: bool) -> Result<(), Refusal> {
    if exists {
        return Err(refuse(
            409,
            "ContainerAlreadyExists",
            "The container already exists.",
        ));
    }
    if containers >= MAX_CONTAINERS {
        return Err(refuse(
            409,
            "SimulatorQuotaExceeded",
            "Local container budget exceeded.",
        ));
    }
    Ok(())
}

/// What all accounts store. Names, types and metadata count as bytes.
pub struct Usage {
    pub blobs: i64,
    pub bytes: i64,
}

/// What a write adds to the usage and what it frees.
#[derive(Default)]
pub struct Write {
    pub blobs: i64,
    pub bytes: usize,
    pub freed: usize,
}

impl Usage {
    pub fn admit(&self, write: &Write) -> Result<(), Refusal> {
        if self.blobs + write.blobs > MAX_BLOBS
            || self.bytes - write.freed as i64 + write.bytes as i64 > MAX_STORED_BYTES
        {
            return Err(refuse(
                409,
                "SimulatorQuotaExceeded",
                "Local physical Azure Blob storage budget exceeded.",
            ));
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests;
