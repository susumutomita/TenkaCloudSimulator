//! Texts of a caller in messages, names without regard to case, and JSON
//! objects that are read member by member.
use crate::message::Members;
use regex::Regex;
use serde_json::value::RawValue;
use std::{collections::BTreeSet, sync::LazyLock};
use tenka_sim_wire::google_azure_json::fold;

/// A text of the caller, bounded for a message.
pub fn clip(text: &str) -> String {
    match text.char_indices().nth(64) {
        Some((end, _)) => format!("{}...", &text[..end]),
        None => text.into(),
    }
}

/// A text of any bytes, with U+FFFD for every byte that is not of a character.
pub fn lossy(bytes: &[u8]) -> String {
    let mut out = String::new();
    for chunk in bytes.utf8_chunks() {
        out.push_str(chunk.valid());
        out.extend(chunk.invalid().iter().map(|_| '\u{fffd}'));
    }
    out
}

/// Whether two names differ at most in the case of their letters.
pub fn same_name(a: &str, b: &str) -> bool {
    a.eq_ignore_ascii_case(b) || !(a.is_ascii() && b.is_ascii()) && fold(a) == fold(b)
}

/// A text in double quotes, with escapes for what has no form of its own.
pub fn quote(text: &str) -> String {
    static VISIBLE: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^[\p{L}\p{M}\p{N}\p{P}\p{S}]$").expect("fixed pattern"));
    let mut out = String::from("\"");
    for c in text.chars() {
        match c {
            '"' | '\\' => out.extend(['\\', c]),
            '\x07' => out.push_str("\\a"),
            '\x08' => out.push_str("\\b"),
            '\x0c' => out.push_str("\\f"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            '\x0b' => out.push_str("\\v"),
            ' '..='~' => out.push(c),
            '\0'..='\x7f' => out.push_str(&format!("\\x{:02x}", u32::from(c))),
            _ if VISIBLE.is_match(c.encode_utf8(&mut [0; 4])) => out.push(c),
            '\0'..='\u{ffff}' => out.push_str(&format!("\\u{:04x}", u32::from(c))),
            _ => out.push_str(&format!("\\U{:08x}", u32::from(c))),
        }
    }
    out.push('"');
    out
}

/// More than any message of these APIs needs.
const DEPTH: usize = 32;

/// The members of one JSON object in which no object repeats a member, in the
/// order of their names. Two names that differ only in case are a repetition.
pub fn object(raw: &[u8]) -> Option<std::collections::BTreeMap<String, &RawValue>> {
    let value: &RawValue = serde_json::from_slice(raw).ok()?;
    if !value.get().starts_with('{') || !distinct(value, 1) {
        return None;
    }
    let Members(pairs) = serde_json::from_str(value.get()).ok()?;
    Some(pairs.into_iter().collect())
}

fn distinct(value: &RawValue, depth: usize) -> bool {
    let text = value.get();
    let inner: Vec<&RawValue> = if text.starts_with('{') {
        let Ok(Members(pairs)) = serde_json::from_str(text) else {
            return false;
        };
        let mut seen = BTreeSet::new();
        if !pairs.iter().all(|(name, _)| seen.insert(fold(name))) {
            return false;
        }
        pairs.into_iter().map(|(_, value)| value).collect()
    } else if text.starts_with('[') {
        serde_json::from_str(text).unwrap_or_default()
    } else {
        return true;
    };
    depth <= DEPTH && inner.into_iter().all(|value| distinct(value, depth + 1))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn names_and_texts_are_written_like_the_go_cli() {
        assert_eq!(clip(&"é".repeat(65)), format!("{}...", "é".repeat(64)));
        assert!(same_name("ſTRING", "string") && !same_name("string", "strings"));
        assert_eq!(
            quote("a\"\\\n\x01é\u{301}\u{200b}\u{e0001}"),
            "\"a\\\"\\\\\\n\\x01é\u{301}\\u200b\\U000e0001\""
        );
    }

    #[test]
    fn a_member_may_stand_once_at_every_level() {
        let names = |raw: &str| object(raw.as_bytes()).map(|o| o.into_keys().collect::<Vec<_>>());
        assert_eq!(
            names(r#"{"b":1,"a":{}}"#),
            Some(vec!["a".into(), "b".into()])
        );
        for raw in [
            "",
            "[]",
            "null",
            "{} 1",
            r#"{"a":1,"A":2}"#,
            r#"{"a":[{"k":1,"K":2}]}"#,
        ] {
            assert_eq!(names(raw), None, "{raw}");
        }
        assert!(
            object(format!("{{\"a\":{}1{}}}", "[".repeat(32), "]".repeat(32)).as_bytes()).is_none()
        );
    }
}
