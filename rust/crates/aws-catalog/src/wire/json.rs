//! Keep duplicate keys visible and stop at the same value as Decoder.Token.
//! Deserialize individual scalars only, so a large exponent stays a number.
use crate::raw::{Fault, MAX_DEPTH, MAX_NODES, normalize};
use std::collections::BTreeSet;
const UNICODE: &str = "Use valid Unicode text in a local message.";
const LIMIT: &str = "Local message JSON exceeds the input limit.";
const VALUE: &str = "Use one JSON message with non-null fields.";
const KEY: &str = "Local message object keys must be unique.";
const STRUCTURE: &str = "Invalid local message JSON structure.";
const TRAILING: &str = "Use one JSON object per message.";
type Check = Result<(), &'static str>;

pub fn unique_group_json(bytes: &[u8]) -> bool {
    check(&normalize(bytes), false).is_ok()
}
pub(super) fn message(bytes: &[u8]) -> Result<(), Fault> {
    if !unicode(bytes) {
        return Err(Fault::invalid(UNICODE));
    }
    check(bytes, true).map_err(Fault::invalid)
}

fn unicode(bytes: &[u8]) -> bool {
    if std::str::from_utf8(bytes).is_err() {
        return false;
    }
    let mut quoted = false;
    let mut data = bytes.iter().copied();
    let unit = |data: &mut std::iter::Copied<std::slice::Iter<'_, u8>>| {
        let mut n = 0;
        for _ in 0..4 {
            n = n * 16 + char::from(data.next()?).to_digit(16)?;
        }
        Some(n)
    };
    while let Some(c) = data.next() {
        if c == b'"' {
            quoted = !quoted;
        } else if quoted && c == b'\\' {
            match data.next() {
                None => return false,
                Some(b'u') => match unit(&mut data) {
                    Some(0xd800..=0xdbff) => {
                        if data.next() != Some(b'\\')
                            || data.next() != Some(b'u')
                            || !matches!(unit(&mut data), Some(0xdc00..=0xdfff))
                        {
                            return false;
                        }
                    }
                    None | Some(0xdc00..=0xdfff) => return false,
                    _ => {}
                },
                _ => {}
            }
        }
    }
    !quoted
}

struct Tokens<'a> {
    rest: &'a [u8],
    message: bool,
    nodes: usize,
}
fn check(bytes: &[u8], message: bool) -> Check {
    let mut t = Tokens {
        rest: bytes,
        message,
        nodes: 0,
    };
    t.value(0, None)?;
    if t.peek().is_some() {
        return Err(TRAILING);
    }
    Ok(())
}
impl Tokens<'_> {
    fn peek(&mut self) -> Option<u8> {
        while matches!(self.rest.first(), Some(b' ' | b'\n' | b'\r' | b'\t')) {
            self.rest = &self.rest[1..];
        }
        self.rest.first().copied()
    }
    fn take(&mut self, c: u8) -> bool {
        if self.peek() != Some(c) {
            return false;
        }
        self.rest = &self.rest[1..];
        true
    }
    fn key(&mut self) -> Result<String, &'static str> {
        if self.peek() != Some(b'"') {
            return Err(KEY);
        }
        let mut d = serde_json::Deserializer::from_slice(self.rest).into_iter::<String>();
        let s = d.next().ok_or(KEY)?.map_err(|_| KEY)?;
        self.rest = &self.rest[d.byte_offset()..];
        Ok(s)
    }
    fn value(&mut self, depth: usize, separator: Option<u8>) -> Check {
        self.nodes += 1;
        if depth > MAX_DEPTH || self.message && self.nodes > MAX_NODES {
            return Err(LIMIT);
        }
        if separator.is_some_and(|c| !self.take(c)) {
            return Err(VALUE);
        }
        let object = self.take(b'{');
        if !object && !self.take(b'[') {
            let Some(c) = self.peek() else {
                return Err(VALUE);
            };
            if self.message && c == b'n' || matches!(c, b']' | b'}' | b',') {
                return Err(VALUE);
            }
            let mut d = serde_json::Deserializer::from_slice(self.rest)
                .into_iter::<&serde_json::value::RawValue>();
            d.next().ok_or(VALUE)?.map_err(|_| VALUE)?;
            self.rest = &self.rest[d.byte_offset()..];
            return Ok(());
        }
        let mut names = BTreeSet::new();
        let mut first = true;
        while !matches!(self.peek(), None | Some(b']' | b'}')) {
            if object {
                if !first && !self.take(b',') {
                    return Err(KEY);
                }
                if !names.insert(self.key()?) {
                    return Err(KEY);
                }
                self.value(depth + 1, Some(b':'))?;
            } else {
                self.value(depth + 1, (!first).then_some(b','))?;
            }
            first = false;
        }
        if self.take(if object { b'}' } else { b']' }) {
            Ok(())
        } else {
            Err(STRUCTURE)
        }
    }
}
