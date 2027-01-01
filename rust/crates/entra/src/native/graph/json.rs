//! Strict reading of JSON objects. Names have an exact case, no name repeats
//! and nothing follows the object.
use serde::de::{Deserialize, Deserializer, MapAccess, Visitor};
use serde_json::value::RawValue;
use std::fmt;
use tenka_sim_rules::entra::directory;
use tenka_sim_wire::local::local_unicode;

/// Levels of lists and objects inside one member.
const MAX_DEPTH: usize = 9_999;

/// The members of one object with the JSON text of their values.
#[derive(Debug)]
pub(super) struct Members(Vec<(String, String)>);

impl Members {
    /// The text of a member, or nothing. No value has an empty text.
    pub fn get(&self, name: &str) -> &str {
        self.find(name).unwrap_or_default()
    }
    pub fn find(&self, name: &str) -> Option<&str> {
        let (_, value) = self.0.iter().find(|(n, _)| n == name)?;
        Some(value)
    }
    /// The short text of a member, see [`field`].
    pub fn field(&self, name: &str) -> String {
        field(self.get(name))
    }
    pub fn is_empty(&self) -> bool {
        self.0.is_empty()
    }
    pub fn iter(&self) -> impl Iterator<Item = (&str, &str)> {
        self.0.iter().map(|(name, value)| (&**name, &**value))
    }
}

struct Entries<'a>(Vec<(String, &'a RawValue)>);

impl<'de> Deserialize<'de> for Entries<'de> {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        struct Object;
        impl<'de> Visitor<'de> for Object {
            type Value = Entries<'de>;
            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("an object")
            }
            fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<Self::Value, A::Error> {
                let mut entries: Vec<(String, _)> = Vec::new();
                while let Some((name, value)) = map.next_entry::<String, _>()? {
                    if entries.iter().any(|(n, _)| *n == name) {
                        return Err(serde::de::Error::custom("repeated member"));
                    }
                    entries.push((name, value));
                }
                Ok(Entries(entries))
            }
        }
        d.deserialize_map(Object)
    }
}

pub(super) fn members(text: &str) -> Option<Members> {
    // An escape that is half of a character stands for U+FFFD.
    let data = local_unicode(text.as_bytes())?;
    let Entries(entries) = serde_json::from_slice(&data).ok()?;
    let entries = entries
        .into_iter()
        .map(|(name, value)| {
            let value = value.get();
            (depth(value) <= MAX_DEPTH).then(|| (name, value.to_owned()))
        })
        .collect::<Option<_>>()?;
    Some(Members(entries))
}

/// Exactly the named members.
pub(super) fn object(text: &str, names: &[&str]) -> Option<Members> {
    let found = members(text)?;
    (found.0.len() == names.len() && names.iter().all(|name| found.find(name).is_some()))
        .then_some(found)
}

/// How deep the lists and objects of a valid JSON text go.
fn depth(json: &str) -> usize {
    let (mut depth, mut deepest, mut inside) = (0_usize, 0, false);
    let mut bytes = json.bytes();
    while let Some(byte) = bytes.next() {
        match byte {
            b'\\' if inside => {
                bytes.next();
            }
            b'"' => inside = !inside,
            b'[' | b'{' if !inside => {
                depth += 1;
                deepest = deepest.max(depth);
            }
            b']' | b'}' if !inside => depth = depth.saturating_sub(1),
            _ => {}
        }
    }
    deepest
}

/// A short text that is not blank. Everything else is empty.
pub(super) fn field(json: &str) -> String {
    string(json)
        .filter(|text| directory::text(text))
        .unwrap_or_default()
}

pub(super) fn string(json: &str) -> Option<String> {
    serde_json::from_str(json).ok()
}

/// A list of texts.
pub(super) fn strings(json: &str) -> Option<Vec<String>> {
    serde_json::from_str(json).ok()
}

/// The JSON texts of the items of a list.
pub(super) fn items(json: &str) -> Option<Vec<String>> {
    let items: Vec<&RawValue> = serde_json::from_str(json).ok()?;
    Some(items.into_iter().map(|item| item.get().into()).collect())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn an_object_is_exact() {
        let found = object(r#" {"a":"x","b":[1, 2]} "#, &["b", "a"]).unwrap();
        assert_eq!((found.field("a").as_str(), found.get("b")), ("x", "[1, 2]"));
        for refused in [
            "",
            "null",
            "[]",
            r#"{"a":1}"#,
            r#"{"A":1,"b":2}"#,
            r#"{"a":1,"b":2,"b":2}"#,
            r#"{"a":1,"b":2}{}"#,
            r#"{"a":1,"b":2,}"#,
            r#"{"a":1,"b":2,"c":3}"#,
        ] {
            assert!(object(refused, &["a", "b"]).is_none(), "{refused}");
        }
    }

    #[test]
    fn half_a_character_is_replaced() {
        let found = members(r#"{"\ud800":"\udc00x"}"#).unwrap();
        assert_eq!(found.field("\u{fffd}"), "\u{fffd}x");
    }

    #[test]
    fn levels_are_bounded() {
        let nested = |n| format!("{{\"a\":{}{}}}", "[".repeat(n), "]".repeat(n));
        assert!(members(&nested(MAX_DEPTH)).is_some());
        assert!(members(&nested(MAX_DEPTH + 1)).is_none());
    }
}
