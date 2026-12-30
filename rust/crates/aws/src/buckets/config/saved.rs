//! Go's stored Tag struct ignores unknown fields, matches names without
//! case sensitivity, and leaves a string unchanged when given null.
use super::{Failure, Tag, rules};
use serde::{
    Deserialize, Deserializer,
    de::{IgnoredAny, MapAccess, Visitor},
};
use std::fmt;

struct Entry(Tag);
struct Fields;

impl<'de> Visitor<'de> for Fields {
    type Value = Entry;
    fn expecting(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        out.write_str("a stored bucket tag")
    }
    fn visit_map<M: MapAccess<'de>>(self, mut map: M) -> Result<Self::Value, M::Error> {
        let mut tag = Tag {
            key: String::new(),
            value: String::new(),
        };
        while let Some(name) = map.next_key::<String>()? {
            let field = if name.eq_ignore_ascii_case("Key")
                || name
                    .strip_prefix('K')
                    .is_some_and(|s| s.eq_ignore_ascii_case("ey"))
            {
                &mut tag.key
            } else if name.eq_ignore_ascii_case("Value") {
                &mut tag.value
            } else {
                map.next_value::<IgnoredAny>()?;
                continue;
            };
            if let Some(value) = map.next_value::<Option<String>>()? {
                *field = value;
            }
        }
        Ok(Entry(tag))
    }
}

impl<'de> Deserialize<'de> for Entry {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        deserializer.deserialize_map(Fields)
    }
}

pub(super) fn decode(raw: &str) -> Result<Vec<Tag>, Failure> {
    let entries: Vec<Entry> = serde_json::from_str(raw).map_err(|_| rules::invalid_state())?;
    let tags: Vec<_> = entries.into_iter().map(|entry| entry.0).collect();
    rules::stored(&tags)?;
    Ok(tags)
}
