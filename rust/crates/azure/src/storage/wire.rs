//! How Blob and Queue read an address and write XML.
use super::Error;
use std::collections::BTreeMap;

impl Error {
    /// The text of Blob and Queue storage, where the usual text is the code.
    pub fn message(&self) -> &'static str {
        if self.text.is_empty() {
            self.code
        } else {
            self.text
        }
    }
}
/// The text behind percent signs, with a space for + in a query. Bytes that
/// are not UTF-8 become NUL, which no name and no option allows.
pub(crate) fn plain(text: &str, query: bool) -> Option<String> {
    if text.match_indices('%').any(|(i, _)| {
        !text
            .as_bytes()
            .get(i + 1..i + 3)
            .is_some_and(|b| b.iter().all(u8::is_ascii_hexdigit))
    }) {
        return None;
    }
    let spaced = if query {
        text.replace('+', " ")
    } else {
        text.to_owned()
    };
    let bytes = percent_encoding::percent_decode_str(&spaced).collect::<Vec<u8>>();
    let mut out = String::with_capacity(bytes.len());
    for chunk in bytes.utf8_chunks() {
        out.push_str(chunk.valid());
        if !chunk.invalid().is_empty() {
            out.push('\0');
        }
    }
    Some(out)
}
/// Every value of every option, or None for a query with a wrong form.
pub(crate) fn options(raw: &str) -> Option<BTreeMap<String, Vec<String>>> {
    let mut out = BTreeMap::<_, Vec<_>>::new();
    for pair in raw.split('&').filter(|s| !s.is_empty()) {
        if pair.contains(';') {
            return None;
        }
        let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
        out.entry(plain(name, true)?)
            .or_default()
            .push(plain(value, true)?);
    }
    Some(out)
}
/// Text and attribute values of XML, where a character that XML cannot hold
/// becomes a replacement character.
pub(crate) fn escape(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for c in s.chars() {
        out.push_str(match c {
            '&' => "&amp;",
            '<' => "&lt;",
            '>' => "&gt;",
            '"' => "&#34;",
            '\'' => "&#39;",
            '\r' => "&#xD;",
            '\n' => "&#xA;",
            '\t' => "&#x9;",
            '\0'..='\u{1f}' | '\u{fffe}' | '\u{ffff}' => "\u{fffd}",
            _ => {
                out.push(c);
                continue;
            }
        });
    }
    out
}
