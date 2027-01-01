//! Filters for keys, labels and tags.
use super::{KeyValue, MAX_NAME, Refusal, invalid, text};
use alloc::{format, string::String, vec::Vec};
use core::mem::take;

/// Five names of 256 characters of four bytes, each of which can be escaped.
pub const MAX_FILTER: usize = 5 * (2 * 4 * MAX_NAME + 3);

/// One value of a filter. The wildcard '*' stands at its end, and for revisions
/// also at its start.
#[derive(Debug, Default, PartialEq, Eq)]
struct Pattern {
    text: String,
    open: bool,
    prefix: bool,
}

#[derive(Debug, PartialEq, Eq)]
pub struct Filter(Vec<Pattern>);

impl Filter {
    /// Read up to five values with commas between them. A backslash takes the
    /// special meaning from '*', ',' and itself. The value "\0" is the empty
    /// name, which only a label can have.
    pub fn parse(name: &str, value: &[u8], open_start: bool) -> Result<Self, Refusal> {
        if value.len() > MAX_FILTER {
            return Err(invalid(name, format!("{name} is too long.")));
        }
        let bad = |at: usize| invalid(name, format!("{name}({}): Invalid character", at + 1));
        let mut out = Vec::new();
        let (mut word, mut part, mut escaped) = (Vec::new(), Pattern::default(), false);
        for i in 0..=value.len() {
            let next = value.get(i).copied();
            if next.is_none() && escaped {
                return Err(bad(i - 1));
            }
            let Some(c) = next.filter(|&c| c != b',' || escaped) else {
                if word == b"\0" && !part.open && !part.prefix {
                    word.clear();
                }
                part.text = text(name, &word)?.into();
                word.clear();
                out.push(take(&mut part));
                if out.len() > 5 {
                    return Err(invalid(name, format!("{name} has at most 5 values.")));
                }
                continue;
            };
            if part.prefix {
                // Nothing follows the wildcard at the end.
                return Err(bad(i));
            } else if escaped {
                word.push(c);
                escaped = false;
            } else if c == b'\\' {
                escaped = true;
            } else if c != b'*' {
                word.push(c);
            } else if open_start
                && word.is_empty()
                && !part.open
                && value.get(i + 1).is_some_and(|&c| c != b',')
            {
                part.open = true;
            } else {
                part.prefix = true;
            }
        }
        Ok(Self(out))
    }

    pub fn matches(&self, value: &str) -> bool {
        self.0.iter().any(|p| {
            let text = p.text.as_str();
            match (p.open, p.prefix) {
                (true, true) => value.contains(text),
                (false, true) => value.starts_with(text),
                (true, false) => value.ends_with(text),
                (false, false) => value == text,
            }
        })
    }

    /// The only value that can match, if there is one.
    pub fn single(&self) -> Option<&str> {
        match self.0.as_slice() {
            [p] if !p.open && !p.prefix => Some(&p.text),
            _ => None,
        }
    }
}

/// Selects key-values by key, label and tags.
pub struct Matcher {
    key: Filter,
    /// None is any label.
    pub label: Option<Filter>,
    /// A tag with exactly this value, which can be null.
    tags: Vec<(String, Option<String>)>,
}

impl Matcher {
    /// Read the filters of a request or of a snapshot, whose parameters are
    /// named with the prefix `at`.
    pub fn new<'a>(
        at: &str,
        key: &[u8],
        label: Option<&[u8]>,
        tags: impl ExactSizeIterator<Item = &'a [u8]>,
        revisions: bool,
    ) -> Result<Self, Refusal> {
        let key = if key.is_empty() { b"*" } else { key };
        let key = Filter::parse(&format!("{at}key"), key, revisions)?;
        let label = label
            .map(|label| Filter::parse(&format!("{at}label"), label, revisions))
            .transpose()?;
        let name = format!("{at}tags");
        if tags.len() > 5 {
            return Err(invalid(&name, "There are at most 5 tag filters."));
        }
        let word = |part: &[u8]| {
            Filter::parse(&name, part, false)?
                .single()
                .map(String::from)
                .ok_or_else(|| invalid(&name, "A tag filter names one value."))
        };
        let mut wanted = Vec::new();
        for tag in tags.filter(|tag| !tag.is_empty()) {
            let Some(cut) = tag.iter().position(|&c| c == b'=') else {
                return Err(invalid(&name, "A tag filter is name=value."));
            };
            let value = &tag[cut + 1..];
            let pair = (word(&tag[..cut])?, word(value)?);
            wanted.push((pair.0, (value != b"\0").then_some(pair.1)));
        }
        Ok(Self {
            key,
            label,
            tags: wanted,
        })
    }

    pub fn matches(&self, kv: &KeyValue) -> bool {
        self.key.matches(&kv.key)
            && self.label.as_ref().is_none_or(|f| f.matches(&kv.label))
            && self
                .tags
                .iter()
                .all(|(name, value)| kv.content.tags.get(name) == Some(value))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn wildcards_stand_only_where_the_service_reads_them() {
        for (value, revisions, yes, no) in [
            ("app*", false, "app1", "ap"),
            (r"a\,b,x\*", false, "x*", "x1"),
            ("*b", true, "ab", "ba"),
            ("*b*", true, "abc", "ac"),
            ("*", true, "", "\0"),
            ("\0", false, "", "a"),
            ("a,", false, "", "b"),
        ] {
            let filter = Filter::parse("key", value.as_bytes(), revisions).unwrap();
            assert!(filter.matches(yes), "{value}");
            assert!(value == "*" || !filter.matches(no), "{value}");
        }
        for (value, revisions, want) in [
            ("*b", false, "key(2): Invalid character"),
            ("a*b", true, "key(3): Invalid character"),
            (r"a\", false, r"key(2): Invalid character"),
            ("**b", true, "key(3): Invalid character"),
            ("a,b,c,d,e,f", false, "key has at most 5 values."),
        ] {
            assert_eq!(
                Filter::parse("key", value.as_bytes(), revisions),
                Err(invalid("key", want)),
                "{value}"
            );
        }
        let long = "a".repeat(MAX_FILTER + 1);
        assert_eq!(
            Filter::parse("key", long.as_bytes(), false),
            Err(invalid("key", "key is too long."))
        );
    }
}
