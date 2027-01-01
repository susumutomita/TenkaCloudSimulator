//! The parts of an XML document in the order of the text.
use super::names::is_name;

#[derive(Clone, Debug, Default, PartialEq, Eq, PartialOrd, Ord)]
pub struct Name {
    pub space: String,
    pub local: String,
}

impl Name {
    pub fn new(space: &str, local: &str) -> Self {
        Self {
            space: space.into(),
            local: local.into(),
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Attribute {
    pub name: Name,
    pub value: String,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Token {
    Start(Name, Vec<Attribute>),
    End(Name),
    Text(String),
    Comment,
    /// A processing instruction or an XML declaration, by its target.
    Instruction(String),
    /// A document type or another declaration without its comments.
    Directive(Vec<u8>),
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Stop {
    End,
    Invalid,
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Strictness {
    Strict,
    /// Also takes a bare ampersand, and an attribute without a value or
    /// without quotes.
    Lenient,
}

pub struct Tokens<'a> {
    text: &'a [u8],
    at: usize,
    strictness: Strictness,
    /// The element that ended together with its start.
    ended: Option<Name>,
}

/// Every end of the document inside of a token is an error.
type Part<T> = Result<T, Stop>;

impl<'a> Tokens<'a> {
    pub fn new(text: &'a [u8], strictness: Strictness) -> Self {
        Self {
            text,
            at: 0,
            strictness,
            ended: None,
        }
    }

    pub fn position(&self) -> usize {
        self.at
    }

    pub fn next(&mut self) -> Result<Token, Stop> {
        if let Some(name) = self.ended.take() {
            return Ok(Token::End(name));
        }
        if self.at == self.text.len() {
            return Err(Stop::End);
        }
        if !self.take(b"<") {
            return self.characters(None).map(Token::Text);
        }
        match self.peek()? {
            b'/' => {
                self.at += 1;
                let name = self.name()?;
                self.space();
                self.expect(b">")?;
                Ok(Token::End(name))
            }
            b'?' => {
                self.at += 1;
                self.instruction()
            }
            b'!' => {
                self.at += 1;
                self.declaration()
            }
            _ => self.start(),
        }
    }

    fn peek(&self) -> Part<u8> {
        self.text.get(self.at).copied().ok_or(Stop::Invalid)
    }

    fn byte(&mut self) -> Part<u8> {
        let byte = self.peek()?;
        self.at += 1;
        Ok(byte)
    }

    fn take(&mut self, expected: &[u8]) -> bool {
        let found = self.text[self.at..].starts_with(expected);
        if found {
            self.at += expected.len();
        }
        found
    }

    fn expect(&mut self, expected: &[u8]) -> Part<()> {
        if self.take(expected) {
            Ok(())
        } else {
            Err(Stop::Invalid)
        }
    }

    fn space(&mut self) {
        while matches!(self.peek(), Ok(b' ' | b'\t' | b'\r' | b'\n')) {
            self.at += 1;
        }
    }

    /// Takes everything before a mark, and the mark.
    fn until(&mut self, mark: &[u8]) -> Part<&'a [u8]> {
        let rest = &self.text[self.at..];
        let length = rest
            .windows(mark.len())
            .position(|window| window == mark)
            .ok_or(Stop::Invalid)?;
        self.at += length + mark.len();
        Ok(&rest[..length])
    }

    fn name_bytes(&mut self) -> &'a [u8] {
        let rest = &self.text[self.at..];
        let length = rest
            .iter()
            .position(|b| b.is_ascii() && !b.is_ascii_alphanumeric() && !b"_:.-".contains(b))
            .unwrap_or(rest.len());
        self.at += length;
        &rest[..length]
    }

    fn whole_name(&mut self) -> Part<&'a str> {
        std::str::from_utf8(self.name_bytes())
            .ok()
            .filter(|name| is_name(name))
            .ok_or(Stop::Invalid)
    }

    /// Splits a name at its colon. One at either end belongs to the name.
    fn name(&mut self) -> Part<Name> {
        let name = self.whole_name()?;
        Ok(match name.split_once(':') {
            Some((_, local)) if local.contains(':') => return Err(Stop::Invalid),
            Some((space, local)) if !space.is_empty() && !local.is_empty() => {
                Name::new(space, local)
            }
            _ => Name::new("", name),
        })
    }

    fn start(&mut self) -> Part<Token> {
        let name = self.name()?;
        let mut attributes = Vec::new();
        loop {
            self.space();
            if self.take(b">") {
                break;
            }
            if self.take(b"/") {
                self.expect(b">")?;
                self.ended = Some(name.clone());
                break;
            }
            let name = self.name()?;
            self.space();
            self.peek()?;
            let value = if self.take(b"=") {
                self.space();
                self.value()?
            } else if self.strictness == Strictness::Lenient {
                name.local.clone()
            } else {
                return Err(Stop::Invalid);
            };
            attributes.push(Attribute { name, value });
        }
        Ok(Token::Start(name, attributes))
    }

    fn value(&mut self) -> Part<String> {
        let quote = self.peek()?;
        if matches!(quote, b'"' | b'\'') {
            self.at += 1;
            return self.characters(Some(quote));
        }
        if self.strictness == Strictness::Strict {
            return Err(Stop::Invalid);
        }
        let mut value = String::new();
        while let letter @ (b'a'..=b'z' | b'A'..=b'Z' | b'0'..=b'9' | b'_' | b':' | b'-') =
            self.peek()?
        {
            value.push(char::from(letter));
            self.at += 1;
        }
        Ok(value)
    }

    fn instruction(&mut self) -> Part<Token> {
        let target = self.whole_name()?;
        self.space();
        let content = self.until(b"?>")?;
        if target == "xml" {
            let version = setting(content, b"version=");
            let encoding = setting(content, b"encoding=");
            if !matches!(version, b"" | b"1.0")
                || self.strictness == Strictness::Strict
                    && !(encoding.is_empty() || encoding.eq_ignore_ascii_case(b"utf-8"))
            {
                return Err(Stop::Invalid);
            }
        }
        Ok(Token::Instruction(target.into()))
    }

    fn declaration(&mut self) -> Part<Token> {
        if self.take(b"-") {
            self.expect(b"-")?;
            self.until(b"--")?;
            self.expect(b">")?;
            return Ok(Token::Comment);
        }
        if self.take(b"[") {
            self.expect(b"CDATA[")?;
            let content = self.until(b"]]>")?;
            return checked(joined(content)).map(Token::Text);
        }
        let mut content = vec![self.byte()?];
        let (mut depth, mut quote) = (0, None);
        loop {
            let byte = self.byte()?;
            match byte {
                b'>' if quote.is_none() && depth == 0 => break,
                _ if quote == Some(byte) => quote = None,
                _ if quote.is_some() => {}
                b'"' | b'\'' => quote = Some(byte),
                b'>' => depth -= 1,
                b'<' if self.take(b"!--") => {
                    self.until(b"-->")?;
                    // Without a space the parts around the comment would join.
                    content.push(b' ');
                    continue;
                }
                b'<' => depth += 1,
                _ => {}
            }
            content.push(byte);
        }
        Ok(Token::Directive(content))
    }

    /// Reads text up to the next element, or a value up to its quote.
    fn characters(&mut self, quote: Option<u8>) -> Part<String> {
        let mut out = Vec::new();
        // The two bytes before, unless they came from a reference.
        let mut before = [0, 0];
        while let Some(&byte) = self.text.get(self.at) {
            if quote.is_none() && before == *b"]]" && byte == b'>' {
                return Err(Stop::Invalid);
            }
            if byte == b'<' {
                if quote.is_some() {
                    return Err(Stop::Invalid);
                }
                break;
            }
            self.at += 1;
            if quote == Some(byte) {
                return checked(out);
            }
            if byte == b'&' {
                self.reference(&mut out)?;
                before = [0, 0];
                continue;
            }
            match byte {
                b'\r' => out.push(b'\n'),
                b'\n' if before[1] == b'\r' => {}
                _ => out.push(byte),
            }
            before = [before[1], byte];
        }
        if quote.is_some() {
            return Err(Stop::Invalid);
        }
        checked(out)
    }

    /// Reads a reference after its ampersand. A document cannot define its own
    /// names here.
    fn reference(&mut self, out: &mut Vec<u8>) -> Part<()> {
        let start = self.at - 1;
        let number = self.take(b"#");
        let (name, radix) = if number {
            let radix = if self.take(b"x") { 16 } else { 10 };
            let rest = &self.text[self.at..];
            let length = rest
                .iter()
                .position(|b| !char::from(*b).is_digit(radix))
                .ok_or(Stop::Invalid)?;
            self.at += length;
            (&rest[..length], radix)
        } else {
            (self.name_bytes(), 0)
        };
        self.peek()?;
        let ended = self.take(b";");
        let found = match name {
            _ if !ended => None,
            _ if number => std::str::from_utf8(name)
                .ok()
                .and_then(|digits| u64::from_str_radix(digits, radix).ok())
                .filter(|code| *code <= u64::from(u32::from(char::MAX)))
                // A half of a surrogate pair is no character.
                .map(|code| {
                    u32::try_from(code)
                        .ok()
                        .and_then(char::from_u32)
                        .unwrap_or(char::REPLACEMENT_CHARACTER)
                }),
            b"lt" => Some('<'),
            b"gt" => Some('>'),
            b"amp" => Some('&'),
            b"apos" => Some('\''),
            b"quot" => Some('"'),
            _ => None,
        };
        match found {
            Some(letter) => {
                let mut buffer = [0; 4];
                out.extend_from_slice(letter.encode_utf8(&mut buffer).as_bytes());
            }
            None if self.strictness == Strictness::Strict => return Err(Stop::Invalid),
            None => out.extend_from_slice(&self.text[start..self.at]),
        }
        Ok(())
    }
}

/// Finds a quoted setting of an XML declaration.
fn setting<'a>(content: &'a [u8], name: &[u8]) -> &'a [u8] {
    let mut rest = content;
    loop {
        let Some(at) = rest.windows(name.len()).position(|window| window == name) else {
            return b"";
        };
        rest = &rest[at + name.len()..];
        let Some((&quote, value)) = rest.split_first() else {
            return b"";
        };
        rest = value;
        if matches!(quote, b'\'' | b'"') {
            let end = value.iter().position(|b| *b == quote);
            return end.map_or(b"", |end| &value[..end]);
        }
    }
}

/// Every kind of line end becomes a line feed.
fn joined(text: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(text.len());
    let mut before = 0;
    for &byte in text {
        match byte {
            b'\r' => out.push(b'\n'),
            b'\n' if before == b'\r' => {}
            _ => out.push(byte),
        }
        before = byte;
    }
    out
}

/// Refuses what is no character of XML.
fn checked(text: Vec<u8>) -> Part<String> {
    let text = String::from_utf8(text).map_err(|_| Stop::Invalid)?;
    let wrong = |c: char| !matches!(c, '\t' | '\n' | '\r' | ' '..='\u{fffd}' | '\u{10000}'..);
    if text.contains(wrong) {
        Err(Stop::Invalid)
    } else {
        Ok(text)
    }
}
