//! S3 continuation tokens are unpadded base64url of a Go JSON struct.
//! Like encoding/json, ignore extra fields, match names case-insensitively,
//! and allow later non-null string values to replace earlier ones.
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, NO_PAD, URL_SAFE_NO_PAD},
};
use serde::de::{Deserializer, IgnoredAny, MapAccess, Visitor};
use std::fmt;
use tenka_sim_core::policy::normalize_json;
use tenka_sim_rules::buckets::listing::Cursor;

pub(super) fn encode(cursor: &Cursor) -> String {
    URL_SAFE_NO_PAD.encode(crate::parameters::wire::encode(cursor))
}

struct Read;
impl<'de> Visitor<'de> for Read {
    type Value = Cursor;
    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("an S3 continuation token")
    }
    fn visit_map<M: MapAccess<'de>>(self, mut map: M) -> Result<Cursor, M::Error> {
        let mut cursor = Cursor::default();
        while let Some(mut key) = map.next_key::<String>()? {
            key.make_ascii_lowercase();
            // The two non-ASCII runes equivalent to ASCII under Go simple folding.
            let dst = match key.replace('K', "k").replace('ſ', "s").as_str() {
                "bucket" => &mut cursor.bucket,
                "prefix" => &mut cursor.prefix,
                "delimiter" => &mut cursor.delimiter,
                "last" => &mut cursor.last,
                _ => {
                    map.next_value::<IgnoredAny>()?;
                    continue;
                }
            };
            if let Some(value) = map.next_value::<Option<String>>()? {
                *dst = value;
            }
        }
        Ok(cursor)
    }
}

pub(super) fn decode(token: &str) -> Option<Cursor> {
    if token.is_empty() {
        return None;
    }
    let bytes = GeneralPurpose::new(
        &alphabet::URL_SAFE,
        NO_PAD.with_decode_allow_trailing_bits(true),
    )
    .decode(token.replace(['\r', '\n'], ""))
    .ok()?;
    let normalized = normalize_json(&bytes);
    let mut decoder = serde_json::Deserializer::from_slice(&normalized);
    let cursor = (&mut decoder).deserialize_map(Read).ok()?;
    decoder.end().ok()?;
    Some(cursor)
}
