//! Preserve document numbers and Query tokens until shape validation.
mod encode;
pub use encode::{encode, encode_text, escape};
use serde_json::value::RawValue;
use std::{borrow::Cow, collections::BTreeMap};
pub const MAX_DEPTH: usize = 24;
pub const MAX_NODES: usize = 4096;

#[derive(Debug, Clone, PartialEq)]
pub enum Raw {
    /// A non-JSON wire string that must fail only during shape validation.
    InvalidUtf8,
    /// Beyond the modeled decoder depth. Keep the source for diagnostics.
    Deferred(String),
    Null,
    Bool(bool),
    Number(String),
    String(String),
    Array(Vec<Raw>),
    Object(BTreeMap<String, Raw>),
}
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Fault {
    pub kind: String,
    pub message: String,
}
impl Fault {
    pub fn invalid(message: impl Into<String>) -> Self {
        Self {
            kind: "validation".into(),
            message: message.into(),
        }
    }
    fn serialization() -> Self {
        Self {
            kind: "serialization".into(),
            message: "Expected one JSON request object.".into(),
        }
    }
}
impl std::fmt::Display for Fault {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(&self.message)
    }
}
impl std::error::Error for Fault {}
/// Go applies the coarse scanner only to large requests carrying a blob.
pub fn bounded_json(data: &[u8]) -> bool {
    let mut values = 1;
    let mut quoted = false;
    let mut iter = data.iter();
    while let Some(c) = iter.next() {
        match c {
            b'\\' if quoted => {
                iter.next();
            }
            b'"' => quoted = !quoted,
            b',' | b'[' | b'{' if !quoted => {
                values += 1;
                if values > MAX_NODES {
                    return false;
                }
            }
            _ => {}
        }
    }
    true
}
// Go replaces each malformed UTF-8 byte and each unpaired surrogate.
pub fn normalize(bytes: &[u8]) -> Cow<'_, [u8]> {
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
/// A JSON value as it was sent, with its numbers and the order of its text kept.
pub fn read(v: &RawValue, depth: usize) -> Result<Raw, Fault> {
    let s = v.get();
    let err = |_| Fault::serialization();
    if depth > MAX_DEPTH {
        return Ok(Raw::Deferred(s.into()));
    }
    Ok(match s.as_bytes()[0] {
        b'{' => Raw::Object(
            serde_json::from_str::<BTreeMap<String, &RawValue>>(s)
                .map_err(err)?
                .into_iter()
                .map(|(k, v)| Ok((k, read(v, depth + 1)?)))
                .collect::<Result<_, Fault>>()?,
        ),
        b'[' => Raw::Array(
            serde_json::from_str::<Vec<&RawValue>>(s)
                .map_err(err)?
                .into_iter()
                .map(|v| read(v, depth + 1))
                .collect::<Result<_, _>>()?,
        ),
        b'"' => Raw::String(serde_json::from_str(s).map_err(err)?),
        b'n' => Raw::Null,
        b'f' => Raw::Bool(false),
        b't' => Raw::Bool(true),
        _ => Raw::Number(s.into()),
    })
}
/// The reference JSON scanner has a separate limit, applied even to
/// fields subsequently refused by the shape decoder.
fn scanned(root: &RawValue) -> Result<(), Fault> {
    let mut depth = 0usize;
    let mut quoted = false;
    let mut bytes = root.get().bytes();
    while let Some(c) = bytes.next() {
        match c {
            b'\\' if quoted => {
                bytes.next();
            }
            b'"' => quoted = !quoted,
            b'[' | b'{' if !quoted => {
                depth += 1;
                if depth > 10_000 {
                    return Err(Fault::serialization());
                }
            }
            b']' | b'}' if !quoted => depth -= 1,
            _ => {}
        }
    }
    Ok(())
}
/// The one JSON value of a stored file, with its repeated members kept.
/// Anything but white space after it refuses the file.
pub fn document(data: &[u8]) -> Result<Box<RawValue>, Fault> {
    let data = normalize(data);
    let mut iter = serde_json::Deserializer::from_slice(&data).into_iter::<&RawValue>();
    let Some(Ok(root)) = iter.next() else {
        return Err(Fault::serialization());
    };
    scanned(root)?;
    if !data[iter.byte_offset()..]
        .iter()
        .all(|c| matches!(c, b' ' | b'\n' | b'\r' | b'\t'))
    {
        return Err(Fault::serialization());
    }
    Ok(root.to_owned())
}
pub fn json_object(data: &[u8]) -> Result<BTreeMap<String, Raw>, Fault> {
    let data = normalize(data);
    if std::str::from_utf8(&data).is_ok_and(|s| s.trim().is_empty()) {
        return Ok(BTreeMap::new());
    }
    let mut iter = serde_json::Deserializer::from_slice(&data).into_iter::<&RawValue>();
    let Some(Ok(root)) = iter.next() else {
        return Err(Fault::serialization());
    };
    scanned(root)?;
    // json.Decoder.More stops on either closing delimiter.
    if data[iter.byte_offset()..]
        .iter()
        .find(|c| !matches!(c, b' ' | b'\n' | b'\r' | b'\t'))
        .is_some_and(|c| !matches!(c, b']' | b'}'))
    {
        return Err(Fault::serialization());
    }
    let Raw::Object(map) = read(root, 0)? else {
        return Err(Fault::serialization());
    };
    Ok(map)
}
/// Exactly one object in valid UTF-8, no deeper than the modeled decoder and
/// without a repeated member. Data planes refuse what a client would lose.
pub fn unique_object(data: &[u8]) -> Option<BTreeMap<String, Raw>> {
    std::str::from_utf8(data).ok()?;
    let data = normalize(data);
    let root = serde_json::from_slice::<&RawValue>(&data).ok()?;
    match unique(root, 0)? {
        Raw::Object(fields) => Some(fields),
        _ => None,
    }
}
fn unique(value: &RawValue, depth: usize) -> Option<Raw> {
    if depth > MAX_DEPTH {
        return None;
    }
    let text = value.get();
    Some(match text.as_bytes().first()? {
        b'{' => {
            let members = serde_json::from_str::<Members<'_>>(text).ok()?.0;
            let mut fields = BTreeMap::new();
            for (name, value) in members {
                if fields.insert(name, unique(value, depth + 1)?).is_some() {
                    return None;
                }
            }
            Raw::Object(fields)
        }
        b'[' => Raw::Array(
            serde_json::from_str::<Vec<&RawValue>>(text)
                .ok()?
                .into_iter()
                .map(|item| unique(item, depth + 1))
                .collect::<Option<_>>()?,
        ),
        _ => read(value, 0).ok()?,
    })
}
/// The members of an object as they stand in the text, repeated ones too.
struct Members<'a>(Vec<(String, &'a RawValue)>);
impl<'de: 'a, 'a> serde::Deserialize<'de> for Members<'a> {
    fn deserialize<D: serde::Deserializer<'de>>(from: D) -> Result<Self, D::Error> {
        struct Visitor;
        impl<'de> serde::de::Visitor<'de> for Visitor {
            type Value = Members<'de>;
            fn expecting(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
                f.write_str("an object")
            }
            fn visit_map<A: serde::de::MapAccess<'de>>(
                self,
                mut map: A,
            ) -> Result<Self::Value, A::Error> {
                let mut out = Vec::new();
                while let Some(member) = map.next_entry()? {
                    out.push(member);
                }
                Ok(Members(out))
            }
        }
        from.deserialize_map(Visitor)
    }
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn syntax_before_shape_depth() {
        let nested = |n| format!(r#"{{"unknown":{}1{}}}"#, "[".repeat(n), "]".repeat(n));
        assert!(json_object(nested(9999).as_bytes()).is_ok());
        assert_eq!(
            json_object(nested(10000).as_bytes()).unwrap_err().kind,
            "serialization"
        );
    }
    #[test]
    fn a_unique_object_has_no_repeated_member_at_any_depth() {
        let found = unique_object(br#" {"n":72.50,"s":"<\ud800>"} "#).unwrap();
        let text = String::from_utf8(encode_text(&Raw::Object(found)).unwrap()).unwrap();
        assert_eq!(text, "{\"n\":72.50,\"s\":\"<\u{fffd}>\"}");
        let nested = |n| format!(r#"{{"a":{}1{}}}"#, "[".repeat(n), "]".repeat(n));
        assert!(unique_object(nested(MAX_DEPTH - 1).as_bytes()).is_some());
        for refused in [
            r#"{"a":1,"a":1}"#,
            r#"{"a":[{"b":1,"\u0062":2}]}"#,
            "[]",
            "null",
            "{} {}",
            "",
            &nested(MAX_DEPTH),
        ] {
            assert!(unique_object(refused.as_bytes()).is_none(), "{refused}");
        }
        assert!(unique_object(b"{\"a\":\"\xff\"}").is_none());
    }
    #[test]
    fn exact_numbers_and_go_replacement() {
        let m = json_object(br#"{"n":0,"n":1.50,"s":"\ud800","a":[1e999]}"#).unwrap();
        assert_eq!(m["n"], Raw::Number("1.50".into()));
        assert_eq!(m["s"], Raw::String("�".into()));
        assert_eq!(m["a"], Raw::Array(vec![Raw::Number("1e999".into())]));
        for data in ["{}{}", "null", "[]", "{", "false", "{\"a\":01}"] {
            assert_eq!(
                json_object(data.as_bytes()).unwrap_err().kind,
                "serialization"
            );
        }
        assert_eq!(document(b" null\n").unwrap().get(), "null");
        for data in ["", " ", "{}]", "{} {}", "{\"a\":01}"] {
            assert!(document(data.as_bytes()).is_err(), "{data}");
        }
        assert!(json_object(b" \t ").unwrap().is_empty());
        assert!(bounded_json(&vec![b'['; MAX_NODES - 1]));
        assert!(!bounded_json(&vec![b'['; MAX_NODES]));
        assert!(bounded_json(
            format!("\"{}\"", ",".repeat(MAX_NODES)).as_bytes()
        ));
    }
}
