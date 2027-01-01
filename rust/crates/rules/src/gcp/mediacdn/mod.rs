//! Media CDN: what its services, origins and keysets may hold, which route a
//! request takes, who signed it and what the cache keeps.
pub mod cache;
pub mod check;
pub mod model;
pub mod route;
pub mod sign;
pub mod template;

use alloc::{string::String, vec::Vec};

/// What needs a codec or a hash, which the adapter has.
pub struct Tools {
    /// Base64 in the URL alphabet without padding.
    pub base64: fn(&str) -> Option<Vec<u8>>,
    /// Whether an Ed25519 public key verifies the signature of a message.
    pub verify: fn(&[u8], &[u8], &[u8]) -> bool,
}

/// One of the three resource types.
#[derive(Debug, PartialEq, Eq)]
pub struct Kind {
    pub collection: &'static str,
    /// The collection without its last letter.
    pub one: &'static str,
    pub message: &'static str,
    /// The most of them in a project.
    pub quota: i64,
    /// The fields of the first level that a request can change.
    pub fields: &'static [&'static str],
}

pub static SERVICES: Kind = Kind {
    collection: "edgeCacheServices",
    one: "edgeCacheService",
    message: "EdgeCacheService",
    quota: 20,
    fields: &["description", "labels", "routing"],
};
pub static ORIGINS: Kind = Kind {
    collection: "edgeCacheOrigins",
    one: "edgeCacheOrigin",
    message: "EdgeCacheOrigin",
    quota: 30,
    fields: &[
        "description",
        "labels",
        "originAddress",
        "maxAttempts",
        "failoverOrigin",
        "retryConditions",
    ],
};
pub static KEYSETS: Kind = Kind {
    collection: "edgeCacheKeysets",
    one: "edgeCacheKeyset",
    message: "EdgeCacheKeyset",
    quota: 10,
    fields: &["description", "labels", "publicKeys"],
};

/// The bytes of a text with percent escapes, None when one is malformed.
pub fn unescape(text: &str, plus: bool) -> Option<Vec<u8>> {
    let mut bytes = text.bytes();
    let mut out = Vec::with_capacity(text.len());
    while let Some(byte) = bytes.next() {
        out.push(match byte {
            b'%' => {
                let high = char::from(bytes.next()?).to_digit(16)?;
                let low = char::from(bytes.next()?).to_digit(16)?;
                (high * 16 + low) as u8
            }
            b'+' if plus => b' ',
            other => other,
        });
    }
    Some(out)
}

/// The ID at the end of a resource name.
pub fn last(name: &str) -> &str {
    name.rsplit('/').next().unwrap_or(name)
}

/// A text of the caller in quotes, at most 64 bytes of it. A character that
/// the cut breaks is lost.
pub fn clip(text: &str) -> String {
    let most = text.len().min(64);
    let whole = (0..=most).rev().find(|n| text.is_char_boundary(*n));
    let whole = whole.unwrap_or(0);
    let mut out = String::from("\"");
    out.push_str(&text[..whole]);
    out.extend((whole..most).map(|_| '\u{fffd}'));
    out.push('"');
    out
}
