use super::{Error, Policy, Result, fmt};
use serde::de::{self, DeserializeSeed, MapAccess, SeqAccess, Visitor};
use std::borrow::Cow;
use std::collections::BTreeSet;
use tenka_sim_rules::policy::{Node, lower, validate};

// Never deserialize through serde_json::Value: a second field would have
// already replaced the first one by the time we validated the policy.
#[derive(Clone, Copy)]
struct Read(u8);
impl<'de> DeserializeSeed<'de> for Read {
    type Value = Node;
    fn deserialize<D: de::Deserializer<'de>>(self, d: D) -> std::result::Result<Node, D::Error> {
        if self.0 > 32 {
            return Err(de::Error::custom("policy nesting exceeds limit"));
        }
        d.deserialize_any(self)
    }
}
impl<'de> Visitor<'de> for Read {
    type Value = Node;
    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("policy string, object or list")
    }
    fn visit_str<E>(self, v: &str) -> std::result::Result<Node, E> {
        Ok(Node::Text(v.to_owned()))
    }
    fn visit_i64<E>(self, _: i64) -> std::result::Result<Node, E> {
        Ok(Node::Number)
    }
    fn visit_u64<E>(self, _: u64) -> std::result::Result<Node, E> {
        Ok(Node::Number)
    }
    fn visit_f64<E>(self, _: f64) -> std::result::Result<Node, E> {
        Ok(Node::Number)
    }
    fn visit_bool<E>(self, _: bool) -> std::result::Result<Node, E> {
        Ok(Node::Bool)
    }
    fn visit_unit<E>(self) -> std::result::Result<Node, E> {
        Ok(Node::Null)
    }
    fn visit_seq<S: SeqAccess<'de>>(self, mut seq: S) -> std::result::Result<Node, S::Error> {
        let mut items = Vec::new();
        while let Some(item) = seq.next_element_seed(Read(self.0 + 1))? {
            items.push(item)
        }
        Ok(Node::Array(items))
    }
    fn visit_map<M: MapAccess<'de>>(self, mut map: M) -> std::result::Result<Node, M::Error> {
        let mut fields = Vec::new();
        let mut seen = BTreeSet::new();
        while let Some(name) = map.next_key::<String>()? {
            if !seen.insert(lower(&name)) {
                return Err(de::Error::custom("duplicate policy field"));
            }
            fields.push((name, map.next_value_seed(Read(self.0 + 1))?));
        }
        Ok(Node::Object(fields))
    }
}
fn invalid(msg: &str) -> Error {
    Error::Invalid(msg.into())
}
// encoding/json.Token reports a byte and scanner state, without source coordinates.
fn syntax(raw: &[u8], e: serde_json::Error) -> String {
    let message = e.to_string();
    let kind = message.split(" at line ").next().unwrap_or_default();
    if (kind == "invalid escape"
        || kind.starts_with("control character")
        || (e.is_eof() && kind.contains("string")))
        && let Some(err) = string_error(raw)
    {
        return err;
    }
    if e.is_eof() {
        // Token returns EOF between complete values but unexpected EOF
        // for an interrupted literal, exponent, escape or string.
        let token = raw
            .rsplit(|b| !b.is_ascii_alphabetic())
            .next()
            .unwrap_or_default();
        let incomplete = raw.last().is_some_and(|b| b"eE.+-".contains(b))
            && !raw.ends_with(b"true")
            && !raw.ends_with(b"false")
            || !token.is_empty()
                && [b"null".as_slice(), b"true", b"false"]
                    .iter()
                    .any(|word| word.len() > token.len() && word.starts_with(token));
        return if kind.contains("string") || incomplete {
            "unexpected EOF"
        } else {
            "EOF"
        }
        .into();
    }
    // Serde reports a line-relative byte column. Recover the complete
    // prefix because punctuation can precede an arbitrary amount of space.
    let line_start: usize = raw
        .split_inclusive(|b| *b == b'\n')
        .take(e.line().saturating_sub(1))
        .map(<[u8]>::len)
        .sum();
    let index = line_start + e.column().saturating_sub(1);
    let Some(&b) = raw.get(index) else {
        return kind.into();
    };
    let bad = format!("invalid character {:?}", char::from(b));
    match kind {
        "expected ident" => {
            for word in ["null", "true", "false"] {
                for i in 1..word.len() {
                    if index >= i && raw[index - i..index] == word.as_bytes()[..i] {
                        return format!(
                            "{bad} in literal {word} (expecting {:?})",
                            char::from(word.as_bytes()[i])
                        );
                    }
                }
            }
            bad
        }
        "key must be a string" if raw[..index].trim_ascii_end().ends_with(b",") => {
            format!("{bad} looking for beginning of object key string")
        }
        "key must be a string" => bad,
        "trailing comma" if b == b'}' => {
            format!("{bad} looking for beginning of object key string")
        }
        "expected `,` or `}`" => format!("{bad} after object key:value pair"),
        "expected `,` or `]`" => format!("{bad} after array element"),
        "invalid escape" => format!("{bad} in string escape code"),
        "invalid number" => {
            let prefix = &raw[..index];
            if prefix.ends_with(b".") {
                return format!("{bad} after decimal point in numeric literal");
            }
            let unsigned = prefix
                .strip_suffix(b"+")
                .or_else(|| prefix.strip_suffix(b"-"))
                .unwrap_or(prefix);
            if unsigned.ends_with(b"e") || unsigned.ends_with(b"E") {
                return format!("{bad} in exponent of numeric literal");
            }
            if b.is_ascii_digit() && prefix.ends_with(b"0") {
                let before = prefix[..prefix.len() - 1].trim_ascii_end();
                let before = before.strip_suffix(b"-").unwrap_or(before);
                return match before.trim_ascii_end().last() {
                    None => "trailing policy data".into(),
                    Some(b':') => format!("{bad} after object key:value pair"),
                    _ => format!("{bad} after array element"),
                };
            }
            format!("{bad} in numeric literal")
        }

        "expected value" | "trailing comma" => format!("{bad} looking for beginning of value"),
        "expected `:`" => format!("{bad} after object key"),
        _ => kind.into(),
    }
}
// serde_json locates an invalid hex escape at the end of the four
// characters. Go reports the first offending byte, even for a short escape.
fn string_error(raw: &[u8]) -> Option<String> {
    let mut inside = false;
    let mut iter = raw.iter().copied();
    while let Some(b) = iter.next() {
        match b {
            b'"' => inside = !inside,
            b'\\' if inside => match iter.next()? {
                b'u' => {
                    for _ in 0..4 {
                        let digit = iter.next()?;
                        if !digit.is_ascii_hexdigit() {
                            return Some(format!(
                                "invalid character {:?} in \\u hexadecimal character escape",
                                char::from(digit)
                            ));
                        }
                    }
                }
                b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't' => {}
                other => {
                    return Some(format!(
                        "invalid character {:?} in string escape code",
                        char::from(other)
                    ));
                }
            },
            0..32 if inside => {
                return Some(format!(
                    "invalid character {:?} in string literal",
                    char::from(b)
                ));
            }
            _ => {}
        }
    }
    None
}

pub(super) fn document(bytes: &[u8], role: bool) -> Result<Policy> {
    let normalized = normalize(bytes);
    let bytes = normalized.as_ref();
    let mut decoder = serde_json::Deserializer::from_slice(bytes);
    let root = Read(0).deserialize(&mut decoder).map_err(|e| {
        invalid(&format!(
            "unsupported or invalid policy: {}",
            syntax(bytes, e)
        ))
    })?;
    decoder
        .end()
        .map_err(|_| invalid("unsupported or invalid policy: trailing policy data"))?;
    validate(root, role).map(Policy).map_err(Error::Invalid)
}

// Go's encoding/json replaces each invalid UTF-8 byte and each unpaired
// surrogate with U+FFFD. Keep valid pairs and escaped backslashes intact.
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
        if !inside && (b.is_ascii_digit() || b == b'-') {
            // The policy grammar has no numeric fields. Retain the token
            // kind without forcing arbitrary-precision literals through f64.
            let start = i;
            while result
                .get(i)
                .is_some_and(|b| matches!(b, b'0'..=b'9' | b'-' | b'+' | b'e' | b'E' | b'.'))
            {
                i += 1;
            }
            let number = &result[start..i];
            if (number.len() > 308 || number.contains(&b'e') || number.contains(&b'E'))
                && serde_json::from_slice::<&serde_json::value::RawValue>(number).is_ok()
            {
                let token = &mut result.to_mut()[start..i];
                token.fill(b' ');
                token[0] = b'0';
            }
            continue;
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
