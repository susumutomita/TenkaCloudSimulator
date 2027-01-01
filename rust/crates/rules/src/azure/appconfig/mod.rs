//! What Azure App Configuration allows, changes and counts.
pub mod filter;
pub mod snapshot;
use alloc::{
    collections::BTreeMap,
    format,
    string::{String, ToString},
};

/// The limits of Azure: a name in characters, the others in bytes.
pub const MAX_NAME: usize = 256;
pub const MAX_KEY_VALUE: usize = 10 << 10;

/// The limits of the simulator.
pub const PAGE: usize = 100;
/// A key-value of 10 KB in the longest JSON spelling.
pub const MAX_REQUEST: usize = 128 << 10;
pub const MAX_KEY_VALUES: i64 = 1000;
pub const MAX_HISTORY: i64 = 5000;
pub const MAX_HISTORY_BYTES: i64 = 8 << 20;
pub const MAX_ALL_HISTORY: i64 = 32 << 20;
pub const MAX_STORED: i64 = 32 << 20;
/// Counts for every row besides its content, in the limits of all stores.
pub const ROW: i64 = 256;

pub type Tags = BTreeMap<String, Option<String>>;

#[derive(Debug, PartialEq, Eq)]
pub enum Refusal {
    /// The parameter, and what is wrong with it.
    Invalid(String, String),
    NotFound,
    /// A condition of the request does not hold.
    Unmet,
    /// The reader already has this state.
    Unchanged,
    /// The key that is read-only.
    Locked(String),
    Exists,
    LargeKeyValue,
    LargeSnapshot,
    OverQuota,
}

pub fn invalid(name: &str, detail: impl Into<String>) -> Refusal {
    Refusal::Invalid(name.to_string(), detail.into())
}

/// A key-value without its address and its state.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Content {
    pub content_type: Option<String>,
    pub value: Option<String>,
    pub tags: Tags,
    pub description: Option<String>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct KeyValue {
    pub key: String,
    /// Empty for no label.
    pub label: String,
    pub etag: String,
    pub locked: bool,
    /// Unix milliseconds.
    pub modified: i64,
    pub content: Content,
}

impl KeyValue {
    /// What counts for the limit of a key-value.
    pub fn size(&self) -> usize {
        let Content {
            content_type,
            value,
            tags,
            description,
        } = &self.content;
        let texts = [content_type, value, description];
        self.key.len()
            + self.label.len()
            + texts.into_iter().flatten().map(String::len).sum::<usize>()
            + tag_size(tags)
    }

    pub fn unlocked(&self) -> Result<(), Refusal> {
        if self.locked {
            return Err(Refusal::Locked(self.key.clone()));
        }
        Ok(())
    }
}

pub fn tag_size(tags: &Tags) -> usize {
    tags.iter()
        .map(|(name, value)| name.len() + value.as_ref().map_or(0, String::len))
        .sum()
}

/// Check a key, a label, or the name or value of a tag.
pub fn text<'a>(name: &str, value: &'a [u8]) -> Result<&'a str, Refusal> {
    core::str::from_utf8(value)
        .ok()
        .filter(|s| !s.contains('\0') && s.chars().count() <= MAX_NAME)
        .ok_or_else(|| {
            invalid(
                name,
                format!("{name} has at most {MAX_NAME} characters, without a null character."),
            )
        })
}

pub fn key_name(key: &[u8]) -> Result<&str, Refusal> {
    if matches!(key, b"" | b"." | b"..") || key.contains(&b'%') {
        return Err(invalid(
            "key",
            "A key is not empty, '.' or '..', and has no '%'.",
        ));
    }
    text("key", key)
}

/// The label of one key-value. None and "\0" are no label.
pub fn label_name(label: &[u8]) -> Result<&str, Refusal> {
    if label == b"\0" {
        return Ok("");
    }
    text("label", label)
}

pub fn check_tags(tags: &Tags) -> Result<(), Refusal> {
    for word in tags.keys().chain(tags.values().flatten()) {
        text("tags", word.as_bytes())?;
    }
    Ok(())
}

/// Check If-Match and If-None-Match against the current entity tag, which is
/// None when there is nothing. The documentation writes the wildcard with
/// quotes, and the official clients without them.
pub fn condition(
    if_match: &str,
    if_none_match: &str,
    etag: Option<&str>,
    reads: bool,
) -> Result<(), Refusal> {
    // None when the header names no tag.
    let matches = |header: &str| {
        header
            .split(',')
            .map(|tag| tag.trim().trim_matches('"'))
            .filter(|tag| !tag.is_empty())
            .map(|tag| etag.is_some_and(|current| tag == "*" || tag == current))
            .reduce(|a, b| a || b)
    };
    if matches(if_match) == Some(false) {
        return Err(Refusal::Unmet);
    }
    if matches(if_none_match) == Some(true) {
        return Err(if reads {
            Refusal::Unchanged
        } else {
            Refusal::Unmet
        });
    }
    Ok(())
}

/// How long a store keeps replaced revisions, in milliseconds.
pub fn retention(free: bool) -> i64 {
    snapshot::default_retention(free) * 1000
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn names_are_counted_in_characters_and_sizes_in_bytes() {
        let long = "é".repeat(MAX_NAME);
        assert_eq!(key_name(long.as_bytes()), Ok(long.as_str()));
        for key in [
            "".into(),
            "..".into(),
            "a%".into(),
            "a\0".into(),
            format!("{long}e"),
        ] {
            assert!(key_name(key.as_bytes()).is_err(), "{key}");
        }
        assert!(key_name(b"\xff").is_err());
        assert_eq!(label_name(b"\0"), Ok(""));
        let kv = KeyValue {
            key: "é".into(),
            label: "l".into(),
            etag: "e".into(),
            locked: true,
            modified: 0,
            content: Content {
                value: Some("v".into()),
                tags: [("a".into(), None), ("b".into(), Some("c".into()))].into(),
                ..Content::default()
            },
        };
        assert_eq!(kv.size(), 7);
        assert_eq!(kv.unlocked(), Err(Refusal::Locked("é".into())));
    }

    #[test]
    fn conditions_take_lists_quotes_and_the_wildcard() {
        let now = Some("a");
        for (if_match, if_none_match, etag, reads, want) in [
            ("", "", None, true, Ok(())),
            ("\"x\", \"a\"", "", now, false, Ok(())),
            ("*", "", None, false, Err(Refusal::Unmet)),
            ("W/\"a\"", "", now, true, Err(Refusal::Unmet)),
            (" , \"\"", "", None, false, Ok(())),
            ("", "\"*\"", None, false, Ok(())),
            ("", "x,a", now, true, Err(Refusal::Unchanged)),
            ("", "*", now, false, Err(Refusal::Unmet)),
            ("x", "a", now, true, Err(Refusal::Unmet)),
        ] {
            assert_eq!(
                condition(if_match, if_none_match, etag, reads),
                want,
                "{if_match} {if_none_match}"
            );
        }
    }
}
