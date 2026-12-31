//! JSON conventions shared by the AWS adapters.
use serde::{
    Deserialize, Deserializer, Serialize,
    de::{MapAccess, Visitor},
};
use serde_json::value::RawValue;
use std::{borrow::Cow, fmt};

pub(crate) struct Fields<'a>(pub(crate) Vec<(String, &'a RawValue)>);
impl<'de> Deserialize<'de> for Fields<'de> {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> std::result::Result<Self, D::Error> {
        struct Read;
        impl<'de> Visitor<'de> for Read {
            type Value = Fields<'de>;
            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("one JSON object")
            }
            fn visit_map<M: MapAccess<'de>>(
                self,
                mut map: M,
            ) -> std::result::Result<Self::Value, M::Error> {
                let mut fields = Vec::new();
                while let Some(entry) = map.next_entry()? {
                    fields.push(entry)
                }
                Ok(Fields(fields))
            }
        }
        deserializer.deserialize_map(Read)
    }
}

// Go replaces each malformed UTF-8 byte and each unpaired surrogate.
pub(crate) fn normalize(bytes: &[u8]) -> Cow<'_, [u8]> {
    fn unit(s: &[u8]) -> Option<u16> {
        let digits = s.strip_prefix(b"\\u")?.get(..4)?;
        if !digits.iter().all(u8::is_ascii_hexdigit) {
            return None;
        }
        u16::from_str_radix(std::str::from_utf8(digits).ok()?, 16).ok()
    }
    let mut result = if std::str::from_utf8(bytes).is_ok() {
        Cow::Borrowed(bytes)
    } else {
        let mut out = Vec::new();
        for chunk in bytes.utf8_chunks() {
            out.extend_from_slice(chunk.valid().as_bytes());
            for _ in chunk.invalid() {
                out.extend_from_slice("\u{fffd}".as_bytes());
            }
        }
        Cow::Owned(out)
    };
    let mut i = 0;
    let mut inside = false;
    while let Some(&b) = result.get(i) {
        if b == b'"' {
            inside = !inside;
        }
        if !inside || b != b'\\' {
            i += 1;
            continue;
        }
        let Some(first) = unit(&result[i..]) else {
            i += 2;
            continue;
        };
        i += 6;
        if (0xd800..=0xdbff).contains(&first)
            && unit(&result[i..]).is_some_and(|u| (0xdc00..=0xdfff).contains(&u))
        {
            i += 6;
        } else if (0xd800..=0xdfff).contains(&first) {
            result.to_mut()[i - 4..i].copy_from_slice(b"fffd");
        }
    }
    result
}

pub(crate) fn encode(value: &impl Serialize) -> String {
    serde_json::to_string(value)
        .expect("JSON-compatible parameter fields")
        .replace('&', r"\u0026")
        .replace('<', r"\u003c")
        .replace('>', r"\u003e")
        .replace('\u{2028}', r"\u2028")
        .replace('\u{2029}', r"\u2029")
}
