//! Reads and writes JSON as Go does: a number keeps its spelling, an object keeps
//! its order and a key that it has twice, and the keys of a written object are in
//! order.
use super::yaml::MAX_DEPTH;
use tenka_sim_rules::cfn::{Object, Value};

#[derive(Clone, Debug, PartialEq)]
pub(crate) enum Json {
    Null,
    Bool(bool),
    Number(String),
    String(String),
    Array(Vec<Json>),
    Object(Vec<(String, Json)>),
}

impl Json {
    /// A field of a Go struct. Its name counts in any case, and the last one wins.
    pub fn field(&self, name: &str) -> Option<&Json> {
        let Self::Object(members) = self else {
            return None;
        };
        let found = members.iter().rev().find(|(key, _)| folded(key, name));
        found.map(|(_, value)| value)
    }

    /// The text that a field of a Go struct has afterwards, or none if the value does not
    /// fit it. A null changes nothing.
    pub fn text_field(&self, name: &str) -> Option<String> {
        let members = match self {
            Self::Null => return Some(String::new()),
            Self::Object(members) => members,
            _ => return None,
        };
        let mut found = String::new();
        for (_, value) in members.iter().filter(|(key, _)| folded(key, name)) {
            match value {
                Self::Null => {}
                Self::String(text) => found.clone_from(text),
                _ => return None,
            }
        }
        Some(found)
    }

    pub fn repeats_a_key(&self) -> bool {
        match self {
            Self::Array(items) => items.iter().any(Self::repeats_a_key),
            Self::Object(members) => {
                let mut names: Vec<_> = members.iter().map(|(name, _)| name).collect();
                names.sort_unstable();
                names.windows(2).any(|pair| pair[0] == pair[1])
                    || members.iter().any(|(_, value)| value.repeats_a_key())
            }
            _ => false,
        }
    }
}

impl From<Json> for Value {
    fn from(json: Json) -> Self {
        match json {
            Json::Null => Self::Null,
            Json::Bool(value) => Self::Bool(value),
            Json::Number(text) => Self::Number(text),
            Json::String(text) => Self::String(text),
            Json::Array(items) => Self::Array(items.into_iter().map(Self::from).collect()),
            Json::Object(members) => Self::Object(
                members
                    .into_iter()
                    .map(|(name, value)| (name, Self::from(value)))
                    .collect(),
            ),
        }
    }
}

/// Go compares the name of a field and a boolean like this. Two letters beyond ASCII count as S
/// and K.
pub(crate) fn folded(key: &str, name: &str) -> bool {
    key.chars().map(fold).eq(name.chars().map(fold))
}

pub(crate) fn fold(char: char) -> char {
    match char {
        '\u{17f}' => 's',
        '\u{212a}' => 'k',
        _ => char.to_ascii_lowercase(),
    }
}

/// A JSON text. `whole` is false for one with bytes that are not UTF-8 or with half
/// of a surrogate pair. Both read as U+FFFD.
pub(crate) struct Text {
    pub json: Json,
    pub whole: bool,
}

/// None for a text that is not JSON or is deeper than a template can be.
pub(crate) fn parse(source: &[u8]) -> Option<Text> {
    let mut reader = Reader {
        source,
        at: 0,
        whole: true,
    };
    let json = reader.value(0)?;
    reader.blanks();
    (reader.at == source.len()).then_some(Text {
        json,
        whole: reader.whole,
    })
}

struct Reader<'a> {
    source: &'a [u8],
    at: usize,
    whole: bool,
}

impl Reader<'_> {
    fn peek(&self) -> Option<u8> {
        self.source.get(self.at).copied()
    }

    fn take(&mut self) -> Option<u8> {
        let byte = self.peek()?;
        self.at += 1;
        Some(byte)
    }

    fn takes(&mut self, wanted: u8) -> bool {
        let found = self.peek() == Some(wanted);
        self.at += usize::from(found);
        found
    }

    fn blanks(&mut self) {
        while matches!(self.peek(), Some(b' ' | b'\t' | b'\r' | b'\n')) {
            self.at += 1;
        }
    }

    fn word(&mut self, word: &str, value: Json) -> Option<Json> {
        let found = self.source[self.at..].starts_with(word.as_bytes());
        self.at += word.len();
        found.then_some(value)
    }

    fn value(&mut self, depth: usize) -> Option<Json> {
        self.blanks();
        match self.peek()? {
            b'{' => self.object(depth + 1),
            b'[' => self.array(depth + 1),
            b'"' => self.string().map(Json::String),
            b't' => self.word("true", Json::Bool(true)),
            b'f' => self.word("false", Json::Bool(false)),
            b'n' => self.word("null", Json::Null),
            _ => self.number(),
        }
    }

    fn array(&mut self, depth: usize) -> Option<Json> {
        self.at += 1;
        let mut items = Vec::new();
        self.blanks();
        if depth > MAX_DEPTH {
            return None;
        }
        if self.takes(b']') {
            return Some(Json::Array(items));
        }
        loop {
            items.push(self.value(depth)?);
            self.blanks();
            match self.take()? {
                b',' => {}
                b']' => return Some(Json::Array(items)),
                _ => return None,
            }
        }
    }

    fn object(&mut self, depth: usize) -> Option<Json> {
        self.at += 1;
        let mut members = Vec::new();
        self.blanks();
        if depth > MAX_DEPTH {
            return None;
        }
        if self.takes(b'}') {
            return Some(Json::Object(members));
        }
        loop {
            self.blanks();
            if self.peek()? != b'"' {
                return None;
            }
            let name = self.string()?;
            self.blanks();
            if !self.takes(b':') {
                return None;
            }
            members.push((name, self.value(depth)?));
            self.blanks();
            match self.take()? {
                b',' => {}
                b'}' => return Some(Json::Object(members)),
                _ => return None,
            }
        }
    }

    fn digits(&mut self) -> Option<()> {
        let start = self.at;
        while self.peek().is_some_and(|byte| byte.is_ascii_digit()) {
            self.at += 1;
        }
        (self.at > start).then_some(())
    }

    fn number(&mut self) -> Option<Json> {
        let start = self.at;
        self.takes(b'-');
        if !self.takes(b'0') {
            self.digits()?;
        }
        if self.takes(b'.') {
            self.digits()?;
        }
        if self.takes(b'e') || self.takes(b'E') {
            let _ = self.takes(b'+') || self.takes(b'-');
            self.digits()?;
        }
        let text = std::str::from_utf8(&self.source[start..self.at]).ok()?;
        Some(Json::Number(text.into()))
    }

    fn string(&mut self) -> Option<String> {
        self.at += 1;
        let mut text = Vec::new();
        loop {
            match self.take()? {
                b'"' => break,
                b'\\' => self.escape(&mut text)?,
                0..=0x1f => return None,
                byte => text.push(byte),
            }
        }
        Some(String::from_utf8(text).unwrap_or_else(|wrong| {
            self.whole = false;
            replace(wrong.as_bytes())
        }))
    }

    fn escape(&mut self, text: &mut Vec<u8>) -> Option<()> {
        let byte = match self.take()? {
            byte @ (b'"' | b'\\' | b'/') => byte,
            b'b' => 0x08,
            b'f' => 0x0c,
            b'n' => b'\n',
            b'r' => b'\r',
            b't' => b'\t',
            b'u' => {
                let unit = self.unit()?;
                let char = char::from_u32(unit).or_else(|| self.pair(unit));
                self.whole &= char.is_some();
                let char = char.unwrap_or(char::REPLACEMENT_CHARACTER);
                text.extend(char.encode_utf8(&mut [0; 4]).as_bytes());
                return Some(());
            }
            _ => return None,
        };
        text.push(byte);
        Some(())
    }

    fn unit(&mut self) -> Option<u32> {
        let mut unit = 0;
        for _ in 0..4 {
            unit = unit << 4 | char::from(self.take()?).to_digit(16)?;
        }
        Some(unit)
    }

    /// The character whose first half is `high`, if the other half follows.
    fn pair(&mut self, high: u32) -> Option<char> {
        let start = self.at;
        if high < 0xdc00 && self.takes(b'\\') && self.takes(b'u') {
            let low = self.unit().filter(|low| (0xdc00..0xe000).contains(low));
            if let Some(low) = low {
                return char::from_u32(0x10000 + ((high - 0xd800) << 10) + (low - 0xdc00));
            }
        }
        self.at = start;
        None
    }
}

/// Go replaces each byte that is no part of a character by itself.
fn replace(mut bytes: &[u8]) -> String {
    let mut text = String::new();
    loop {
        match std::str::from_utf8(bytes) {
            Ok(rest) => {
                text.push_str(rest);
                return text;
            }
            Err(wrong) => {
                let (good, rest) = bytes.split_at(wrong.valid_up_to());
                text.push_str(&String::from_utf8_lossy(good));
                text.push(char::REPLACEMENT_CHARACTER);
                bytes = &rest[1..];
            }
        }
    }
}

/// How Go's encoder treats `<`, `>` and `&`.
#[derive(Clone, Copy, PartialEq)]
pub(crate) enum Html {
    Escape,
    Keep,
}

pub(super) fn text(value: &Value, html: Html) -> String {
    let mut output = String::new();
    write(value, html, &mut output);
    output
}

pub(super) fn write(value: &Value, html: Html, output: &mut String) {
    match value {
        Value::Null => output.push_str("null"),
        Value::Bool(value) => output.push_str(if *value { "true" } else { "false" }),
        Value::Number(text) => output.push_str(text),
        Value::String(text) => write_string(text, html, output),
        Value::Array(items) => {
            output.push('[');
            for (at, item) in items.iter().enumerate() {
                if at > 0 {
                    output.push(',');
                }
                write(item, html, output);
            }
            output.push(']');
        }
        Value::Object(members) => write_object(members, html, output),
    }
}

pub(super) fn write_object(members: &Object, html: Html, output: &mut String) {
    output.push('{');
    for (at, (name, value)) in members.iter().enumerate() {
        if at > 0 {
            output.push(',');
        }
        write_string(name, html, output);
        output.push(':');
        write(value, html, output);
    }
    output.push('}');
}

pub(crate) fn write_string(text: &str, html: Html, output: &mut String) {
    output.push('"');
    for char in text.chars() {
        match char {
            '"' => output.push_str("\\\""),
            '\\' => output.push_str("\\\\"),
            '\u{8}' => output.push_str("\\b"),
            '\u{c}' => output.push_str("\\f"),
            '\n' => output.push_str("\\n"),
            '\r' => output.push_str("\\r"),
            '\t' => output.push_str("\\t"),
            '\0'..='\u{1f}' | '\u{2028}' | '\u{2029}' => escape(char, output),
            '<' | '>' | '&' if html == Html::Escape => escape(char, output),
            _ => output.push(char),
        }
    }
    output.push('"');
}

/// Writes a character as the one or two units that it has in UTF-16.
pub(super) fn escape(char: char, output: &mut String) {
    for unit in char.encode_utf16(&mut [0; 2]) {
        output.push_str(&format!("\\u{unit:04x}"));
    }
}
