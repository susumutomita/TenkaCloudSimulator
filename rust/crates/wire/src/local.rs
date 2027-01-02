//! JSON and actor checks shared by local exercise routes and terminal frames.
mod media;
pub use media::{content_type, form_media_type, parameters};
mod unicode;
pub use unicode::local as local_unicode;
pub use unicode::valid_unicode_escapes;

use http::{HeaderMap, Request, header};
use serde::de::{Deserialize, Deserializer, MapAccess, Visitor};
use serde_json::value::RawValue;
use std::{
    borrow::Cow,
    collections::{BTreeMap, BTreeSet},
    fmt,
};
use tenka_sim_rules::{local, policy::lower};

// Keep duplicate members visible and leave numbers unconverted, as with
// Decoder.UseNumber. A map or floating-point projection would lose information.
struct Object<'a>(Vec<(String, &'a RawValue)>);

impl<'de> Deserialize<'de> for Object<'de> {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        struct Members;
        impl<'de> Visitor<'de> for Members {
            type Value = Object<'de>;

            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("a JSON object")
            }

            fn visit_map<M: MapAccess<'de>>(self, mut map: M) -> Result<Self::Value, M::Error> {
                let mut entries = Vec::new();
                while let Some(entry) = map.next_entry()? {
                    entries.push(entry);
                }
                Ok(Object(entries))
            }
        }
        d.deserialize_map(Members)
    }
}

fn terminal_value(value: &RawValue, depth: u8) -> bool {
    if depth > 8 {
        return false;
    }
    let raw = value.get();
    if raw.starts_with('{') {
        let Ok(Object(entries)) = serde_json::from_str(raw) else {
            return false;
        };
        let mut seen = BTreeSet::new();
        entries
            .into_iter()
            .all(|(name, item)| seen.insert(lower(&name)) && terminal_value(item, depth + 1))
    } else if raw.starts_with('[') {
        serde_json::from_str::<Vec<&RawValue>>(raw).is_ok_and(|items| {
            items
                .into_iter()
                .all(|item| terminal_value(item, depth + 1))
        })
    } else {
        true
    }
}

/// Validated bytes for subsequent decoding into a terminal message type.
/// The message-specific decoder remains responsible for unknown fields.
pub fn terminal_document(raw: &[u8]) -> Option<Cow<'_, [u8]>> {
    if raw.len() > 12_000 {
        return None;
    }
    let data = unicode::local(raw)?;
    let root = serde_json::from_slice::<&RawValue>(&data).ok()?;
    if !root.get().starts_with('{') || !terminal_value(root, 0) {
        return None;
    }
    Some(data)
}

pub fn terminal_json(raw: &[u8]) -> bool {
    terminal_document(raw).is_some()
}

/// Accept exactly the requested names, with nonempty string values.
/// With no required fields even a whitespace-only body is invalid.
pub fn local_text_fields(
    request: &Request<Vec<u8>>,
    limit: usize,
    fields: &[&str],
) -> Option<BTreeMap<String, String>> {
    let headers = request.headers();
    if headers.contains_key(header::CONTENT_ENCODING) {
        return None;
    }
    let body = request.body();
    if fields.is_empty() {
        return body.is_empty().then(BTreeMap::new);
    }
    let mut types = headers.get_all(header::CONTENT_TYPE).iter();
    media::json(types.next()?.as_bytes())?;
    if types.next().is_some() || body.len() > limit {
        return None;
    }
    let data = unicode::local(body)?;
    let Object(entries) = serde_json::from_slice(&data).ok()?;
    let decoded = entries
        .into_iter()
        .map(|(name, raw)| serde_json::from_str(raw.get()).map(|text| (name, text)))
        .collect::<Result<Vec<_>, _>>()
        .ok()?;
    local::text(fields, decoded)
}

/// Call only after simulator authentication. Services must additionally
/// authorize the specific actor for the requested operation.
pub fn local_actor_request(headers: &HeaderMap, temporary: bool, console_scoped: bool) -> bool {
    local::actor(
        temporary,
        console_scoped,
        headers.contains_key(header::AUTHORIZATION) || headers.contains_key("x-amz-security-token"),
        headers.get_all("x-simulator-principal").iter().count(),
    )
}

#[cfg(test)]
mod tests;
