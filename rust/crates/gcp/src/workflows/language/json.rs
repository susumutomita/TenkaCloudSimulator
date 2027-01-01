//! JSON as Go's encoding/json reads and writes it.
use super::{
    number,
    value::{MAX_DEPTH, R, Value, fits, value_error},
};
use std::collections::BTreeMap;

/// How deep lists and maps can stand in one another before the text counts as
/// not valid.
const DEEPEST: usize = 10_000;

pub fn text(text: &str) -> String {
    let mut out = String::with_capacity(text.len() + 2);
    write_text(text, &mut out);
    out
}
fn write_text(text: &str, out: &mut String) {
    out.push('"');
    for c in text.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\x08' => out.push_str("\\b"),
            '\x0C' => out.push_str("\\f"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            '\0'..='\x1F' | '\u{2028}' | '\u{2029}' => {
                out.push_str(&format!("\\u{:04x}", u32::from(c)));
            }
            c => out.push(c),
        }
    }
    out.push('"');
}

/// Writes a value. Its depth is limited, so this can call itself.
pub fn encode(value: &Value, prefix: &str, indent: &str) -> R<String> {
    let mut out = String::new();
    let pretty = !prefix.is_empty() || !indent.is_empty();
    write(value, &mut out, pretty.then_some((prefix, indent)), 0)?;
    Ok(out)
}
fn write(value: &Value, out: &mut String, pretty: Option<(&str, &str)>, depth: usize) -> R<()> {
    let line = |out: &mut String, depth: usize| {
        if let Some((prefix, indent)) = pretty {
            out.push('\n');
            out.push_str(prefix);
            (0..depth).for_each(|_| out.push_str(indent));
        }
    };
    match value {
        Value::Null => out.push_str("null"),
        Value::Bool(b) => out.push_str(if *b { "true" } else { "false" }),
        Value::Int(n) => out.push_str(&n.to_string()),
        Value::Double(f) if f.is_finite() => out.push_str(&number::json(*f)),
        Value::Double(_) => return value_error("The double is not a finite number"),
        Value::Text(text) => write_text(text, out),
        Value::Bytes(_) => {
            return value_error(
                "Bytes cannot be encoded as JSON. Encode them with base64.encode or decode them with text.decode",
            );
        }
        Value::List(list) => {
            out.push('[');
            for (i, item) in list.items.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                line(out, depth + 1);
                write(item, out, pretty, depth + 1)?;
            }
            if !list.items.is_empty() {
                line(out, depth);
            }
            out.push(']');
        }
        Value::Map(map) => {
            out.push('{');
            for (i, (name, member)) in map.members.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                line(out, depth + 1);
                write_text(name, out);
                out.push_str(if pretty.is_some() { ": " } else { ":" });
                write(member, out, pretty, depth + 1)?;
            }
            if !map.members.is_empty() {
                line(out, depth);
            }
            out.push('}');
        }
    }
    Ok(())
}

/// Reads one JSON value. The caller limits the length of the text.
pub fn decode(bytes: &[u8]) -> R<Value> {
    let Ok(text) = std::str::from_utf8(bytes) else {
        return value_error("The JSON text is not valid UTF-8");
    };
    let mut reader = Reader { text, at: 0 };
    if reader.check().is_none() {
        return value_error("The text is not valid JSON");
    }
    reader.spaces();
    if reader.at < text.len() {
        return value_error("The text is not one JSON value");
    }
    Reader { text, at: 0 }.value(0)
}

struct Reader<'a> {
    text: &'a str,
    at: usize,
}

impl Reader<'_> {
    fn peek(&self) -> u8 {
        self.text.as_bytes().get(self.at).copied().unwrap_or(0)
    }
    fn take(&mut self, byte: u8) -> bool {
        let found = self.peek() == byte && self.at < self.text.len();
        self.at += usize::from(found);
        found
    }
    fn spaces(&mut self) {
        while matches!(self.peek(), b' ' | b'\t' | b'\n' | b'\r') {
            self.at += 1;
        }
    }

    /// Passes one value, if it is valid. This needs no stack for its depth.
    fn check(&mut self) -> Option<()> {
        let mut open = Vec::new();
        loop {
            self.spaces();
            match self.peek() {
                first @ (b'[' | b'{') => {
                    self.at += 1;
                    self.spaces();
                    let end = first + 2;
                    if open.len() == DEEPEST {
                        return None;
                    }
                    if !self.take(end) {
                        open.push(end);
                        if end == b'}' {
                            self.check_key()?;
                        }
                        continue;
                    }
                }
                b'"' => self.check_text()?,
                b'-' | b'0'..=b'9' => self.check_number()?,
                _ => {
                    let word = ["true", "false", "null"];
                    let rest = &self.text[self.at..];
                    self.at += word.iter().find(|w| rest.starts_with(**w))?.len();
                }
            }
            loop {
                let Some(end) = open.last().copied() else {
                    return Some(());
                };
                self.spaces();
                if self.take(b',') {
                    if end == b'}' {
                        self.spaces();
                        self.check_key()?;
                    }
                    break;
                }
                if !self.take(end) {
                    return None;
                }
                open.pop();
            }
        }
    }
    fn check_key(&mut self) -> Option<()> {
        self.check_text()?;
        self.spaces();
        self.take(b':').then_some(())
    }
    fn check_text(&mut self) -> Option<()> {
        if !self.take(b'"') {
            return None;
        }
        loop {
            let c = self.peek();
            self.at += 1;
            match c {
                b'"' => return Some(()),
                b'\\' => {
                    let c = self.peek();
                    self.at += 1;
                    match c {
                        b'u' => {
                            let digits = self.text.as_bytes().get(self.at..self.at + 4)?;
                            if !digits.iter().all(u8::is_ascii_hexdigit) {
                                return None;
                            }
                            self.at += 4;
                        }
                        b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't' => {}
                        _ => return None,
                    }
                }
                0..=0x1F => return None,
                _ => {}
            }
        }
    }
    fn digits(&mut self) -> Option<()> {
        let from = self.at;
        while self.peek().is_ascii_digit() {
            self.at += 1;
        }
        (self.at > from).then_some(())
    }
    fn check_number(&mut self) -> Option<()> {
        self.take(b'-');
        if !self.take(b'0') {
            self.digits()?;
        }
        if self.take(b'.') {
            self.digits()?;
        }
        if self.take(b'e') || self.take(b'E') {
            if !self.take(b'+') {
                self.take(b'-');
            }
            self.digits()?;
        }
        Some(())
    }

    /// Reads a value of a text that is checked, and passes it also when a
    /// variable cannot hold it.
    fn value(&mut self, depth: usize) -> R<Value> {
        if depth > MAX_DEPTH {
            let _ = self.check();
            return fits(0, depth).map(|()| Value::Null);
        }
        self.spaces();
        let from = self.at;
        match self.peek() {
            b'[' => {
                let mut items = Vec::new();
                self.members(b']', |reader| items.push(reader.value(depth + 1)));
                Value::list(items.into_iter().collect::<R<_>>()?)
            }
            b'{' => {
                // Only the last one of a name counts, also when it is wrong.
                let mut members = BTreeMap::new();
                self.members(b'}', |reader| {
                    let name = reader.string();
                    reader.spaces();
                    reader.take(b':');
                    members.insert(name, reader.value(depth + 1));
                });
                let members = members.into_iter().map(|(name, v)| Ok((name, v?)));
                Value::map(members.collect::<R<_>>()?)
            }
            b'"' => Value::string(self.string()),
            b'-' | b'0'..=b'9' => {
                let _ = self.check_number();
                let text = &self.text[from..self.at];
                match (number::integer(text), number::double(text)) {
                    (Some(n), _) => Ok(Value::Int(n)),
                    (None, Some(f)) => Ok(Value::Double(f)),
                    _ => value_error("The JSON text has a number that a double cannot hold"),
                }
            }
            first => {
                self.at += if first == b'f' { 5 } else { 4 };
                Ok(match first {
                    b't' => Value::Bool(true),
                    b'f' => Value::Bool(false),
                    _ => Value::Null,
                })
            }
        }
    }
    fn members(&mut self, end: u8, mut read: impl FnMut(&mut Self)) {
        self.at += 1;
        self.spaces();
        while !self.take(end) && self.at < self.text.len() {
            read(self);
            self.spaces();
            self.take(b',');
            self.spaces();
        }
    }
    fn string(&mut self) -> String {
        let mut out = String::new();
        self.at += 1;
        loop {
            let rest = &self.text[self.at..];
            let plain = rest.find(['"', '\\']).unwrap_or(rest.len());
            out.push_str(&rest[..plain]);
            self.at += plain;
            if self.peek() != b'\\' {
                self.at += 1;
                return out;
            }
            self.at += 2;
            match rest.as_bytes().get(plain + 1) {
                Some(b'u') => {
                    let high = self.unit();
                    let low = self.text[self.at..].starts_with("\\u").then(|| {
                        let before = self.at;
                        self.at += 2;
                        (self.unit(), before)
                    });
                    match (high, low) {
                        (0xD800..0xDC00, Some((low @ 0xDC00..0xE000, _))) => {
                            let code = 0x10000 + ((high - 0xD800) << 10) + (low - 0xDC00);
                            out.push(char::from_u32(code).unwrap_or('\u{FFFD}'));
                        }
                        (_, low) => {
                            if let Some((_, before)) = low {
                                self.at = before;
                            }
                            out.push(char::from_u32(high).unwrap_or('\u{FFFD}'));
                        }
                    }
                }
                Some(b'b') => out.push('\x08'),
                Some(b'f') => out.push('\x0C'),
                Some(b'n') => out.push('\n'),
                Some(b'r') => out.push('\r'),
                Some(b't') => out.push('\t'),
                Some(other) => out.push(char::from(*other)),
                None => return out,
            }
        }
    }
    fn unit(&mut self) -> u32 {
        let digits = self.text.get(self.at..self.at + 4).unwrap_or("0");
        self.at += 4;
        u32::from_str_radix(digits, 16).unwrap_or(0)
    }
}
