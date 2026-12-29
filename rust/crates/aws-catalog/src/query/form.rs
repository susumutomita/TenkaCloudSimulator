//! Keep borrowed prefixes and values. A form with a long shared prefix
//! allocates one node per distinct dotted segment, never one String per path.
use super::{Fault, MAX_DEPTH, MAX_NODES};
use std::{
    borrow::Cow,
    cell::Cell,
    collections::{BTreeMap, btree_map::Entry},
    fmt::Write,
};

const MAX_SEGMENTS: usize = 2 * MAX_DEPTH + 2;
const MAX_NAME: usize = 256;

fn clip(text: &str) -> Cow<'_, str> {
    if text.len() <= MAX_NAME {
        return Cow::Borrowed(text);
    }
    Cow::Owned(format!(
        "{}...",
        crate::form::xml_text(&text.as_bytes()[..MAX_NAME])
    ))
}

pub(super) fn quote(text: &str) -> String {
    // Go's %q escapes invalid trailing bytes individually if clipping
    // splits a UTF-8 code point.
    static PRINTABLE: std::sync::LazyLock<regex::Regex> =
        std::sync::LazyLock::new(|| regex::Regex::new(r"[\pL\pM\pN\pP\pS]").unwrap());
    let end = text.floor_char_boundary(MAX_NAME);
    let mut out = String::from("\"");
    for c in text[..end].chars() {
        match c {
            '\t' => out.push_str("\\t"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '"' | '\\' => {
                out.push('\\');
                out.push(c);
            }
            c if c.is_ascii_control() => write!(out, "\\x{:02x}", c as u32).unwrap(),
            c if !c.is_ascii() && !PRINTABLE.is_match(c.encode_utf8(&mut [0; 4])) => {
                if c as u32 <= 0xffff {
                    write!(out, "\\u{:04x}", c as u32).unwrap()
                } else {
                    write!(out, "\\U{:08x}", c as u32).unwrap()
                }
            }
            c => out.push(c),
        }
    }
    if text.len() > MAX_NAME {
        for b in &text.as_bytes()[end..MAX_NAME] {
            write!(out, "\\x{b:02x}").unwrap()
        }
        out.push_str("...");
    }
    out.push('"');
    out
}

fn xml(text: &str) -> bool {
    text.chars()
        .all(|c| matches!(c,'\t'|'\n'|'\r'|' '..='\u{d7ff}'|'\u{e000}'..='\u{fffd}'|'\u{10000}'..))
}

#[derive(Default)]
pub(super) struct Node<'a> {
    prefix: &'a str,
    pub value: Option<&'a str>,
    pub children: BTreeMap<&'a str, Node<'a>>,
    used: Cell<bool>,
}

impl<'a> Node<'a> {
    pub fn build<T: AsRef<[u8]>>(form: &'a BTreeMap<T, Vec<T>>) -> Result<Self, Fault> {
        let mut root = Self::default();
        let mut nodes = 0;
        for (key, values) in form {
            let key = key.as_ref();
            let clipped = || {
                if key.len() > MAX_NAME {
                    format!("{}...", crate::form::xml_text(&key[..MAX_NAME]))
                } else {
                    crate::form::xml_text(key)
                }
            };
            let [value] = values.as_slice() else {
                return Err(Fault::invalid(format!(
                    "Parameter {} must appear once.",
                    clipped()
                )));
            };
            if key.iter().filter(|&&b| b == b'.').count() >= MAX_SEGMENTS {
                return Err(Fault::invalid(format!(
                    "Parameter {} exceeds the simulator's bounded nesting.",
                    clipped()
                )));
            }
            let Ok(key) = std::str::from_utf8(key) else {
                let mut valid = String::new();
                let mut invalid = false;
                for chunk in key.utf8_chunks() {
                    valid.push_str(chunk.valid());
                    if !chunk.invalid().is_empty() && (!invalid || !chunk.valid().is_empty()) {
                        valid.push('?');
                    }
                    invalid = !chunk.invalid().is_empty();
                }
                return Err(Fault::invalid(format!(
                    "Parameter {} contains characters XML 1.0 cannot carry.",
                    clip(&valid)
                )));
            };
            let Some(value) = std::str::from_utf8(value.as_ref())
                .ok()
                .filter(|v| xml(key) && xml(v))
            else {
                return Err(Fault::invalid(format!(
                    "Parameter {} contains characters XML 1.0 cannot carry.",
                    clip(key)
                )));
            };
            let mut node = &mut root;
            let mut end = 0;
            for part in key.split('.') {
                if part.is_empty() {
                    return Err(Fault::invalid(format!(
                        "Malformed parameter name {}.",
                        quote(key)
                    )));
                }
                end += part.len();
                node = match node.children.entry(part) {
                    Entry::Occupied(old) => old.into_mut(),
                    Entry::Vacant(new) => {
                        nodes += 1;
                        if nodes > MAX_NODES {
                            return Err(Fault::invalid(
                                "The request has more parameters than the simulator's bounded size.",
                            ));
                        }
                        new.insert(Self {
                            prefix: &key[..end],
                            ..Self::default()
                        })
                    }
                };
                end += 1;
            }
            node.value = Some(value);
        }
        Ok(root)
    }

    pub fn path(&self) -> Cow<'_, str> {
        clip(self.prefix)
    }
    pub fn consume(&self) {
        self.used.set(true)
    }
    pub fn unused(&self) -> Option<Cow<'_, str>> {
        if self.value.is_some() && !self.used.get() {
            return Some(self.path());
        }
        self.children.values().find_map(Self::unused)
    }
    pub fn indexed(&self) -> Result<Vec<&Self>, Fault> {
        if self.value.is_some() {
            return Err(Fault::invalid(format!(
                "Parameter {} must not carry a value.",
                self.path()
            )));
        }
        let mut items = Vec::with_capacity(self.children.len());
        for (&part, child) in &self.children {
            let index = part
                .parse::<usize>()
                .ok()
                .filter(|n| *n >= 1 && *n <= self.children.len() && n.to_string() == part)
                .ok_or_else(|| {
                    Fault::invalid(format!(
                        "Parameter {} must be numbered consecutively from 1.",
                        child.path()
                    ))
                })?;
            items.push((index, child));
        }
        items.sort_unstable_by_key(|(n, _)| *n);
        Ok(items.into_iter().map(|(_, child)| child).collect())
    }
}

#[test]
fn quoted_combining_mark() {
    assert_eq!(quote(".e\u{301}"), "\".e\u{301}\"");
}

#[test]
fn clipping_preserves_one_xml_replacement_per_partial_byte() {
    let key = format!("{}界", "A".repeat(254));
    let form = BTreeMap::from([(key, vec!["\u{1}".to_owned()])]);
    let fault = Node::build(&form).err().unwrap();
    assert!(
        fault
            .message
            .ends_with("��... contains characters XML 1.0 cannot carry.")
    );
}
