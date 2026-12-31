use crate::form::media::parameter;
use std::collections::{BTreeMap, BTreeSet};

fn decode(s: &str) -> Option<Vec<u8>> {
    if !s.split('%').skip(1).all(|tail| {
        tail.as_bytes()
            .get(..2)
            .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit))
    }) {
        return None;
    }
    Some(percent_encoding::percent_decode_str(s).collect())
}
fn extended(s: &str) -> Option<Vec<u8>> {
    let (charset, s) = s.split_once(char::from(39))?;
    let (_, s) = s.split_once(char::from(39))?;
    if charset.eq_ignore_ascii_case("us-ascii") || charset.eq_ignore_ascii_case("utf-8") {
        decode(s)
    } else {
        None
    }
}

// ParseMediaType combines RFC 2231 continuations up to the first gap.
// Extended parameters replace plain ones only when decoding succeeds.
pub(super) fn valid(header: &str) -> bool {
    let (base, mut tail) = header.split_at(header.find(';').unwrap_or(header.len()));
    if !base
        .trim()
        .eq_ignore_ascii_case("application/x-amz-json-1.1")
    {
        return false;
    }
    let mut parts = BTreeMap::new();
    let mut plain = BTreeMap::new();
    let mut bases = BTreeSet::new();
    while !matches!(tail.trim(), "" | ";") {
        let Some((key, value, rest)) = parameter(tail) else {
            return false;
        };
        if parts.get(&key).is_some_and(|old| old != &value) {
            return false;
        }
        if let Some((name, _)) = key.split_once('*') {
            bases.insert(name.to_string());
        } else {
            plain.insert(key.clone(), value.as_bytes().to_vec());
        }
        parts.insert(key, value);
        tail = rest;
    }
    for key in bases {
        if let Some(s) = parts.get(&format!("{key}*")) {
            if let Some(bytes) = extended(s) {
                plain.insert(key, bytes);
            }
            continue;
        }
        let mut bytes = Vec::new();
        for index in 0.. {
            let field = format!("{key}*{index}");
            if let Some(s) = parts.get(&field) {
                bytes.extend_from_slice(s.as_bytes());
            } else if let Some(s) = parts.get(&format!("{field}*")) {
                let value = if index == 0 { extended(s) } else { decode(s) };
                if let Some(v) = value {
                    bytes.extend(v);
                }
            } else {
                if index > 0 {
                    plain.insert(key, bytes);
                }
                break;
            }
        }
    }
    plain.is_empty()
        || plain.len() == 1
            && plain
                .get("charset")
                .is_some_and(|v| v.eq_ignore_ascii_case(b"utf-8"))
}
