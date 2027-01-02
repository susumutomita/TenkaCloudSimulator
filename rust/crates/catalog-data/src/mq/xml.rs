//! A strict XML scanner that accepts and refuses what the reference decoder
//! does, so a document that one simulator stores is never refused by another.
//! Every problem of the syntax has the same answer, so it has no detail here.
mod names;

pub(super) struct Malformed;
type Result<T> = std::result::Result<T, Malformed>;

/// A name as it is written: the prefix and the local part.
type Name = (String, String);

pub(super) enum Token {
    /// An element outside every other one. Only its own tag can declare the
    /// name space of its name.
    Root {
        space: String,
        local: String,
    },
    Text(String),
    Directive,
    /// Another tag, a comment or a processing instruction.
    Skipped,
}

pub(super) struct Scanner<'a> {
    data: &'a [u8],
    at: usize,
    open: Vec<Name>,
    /// The last start tag was of the form `<a/>`.
    closing: bool,
}

impl<'a> Scanner<'a> {
    pub fn new(text: &'a str) -> Self {
        Self {
            data: text.as_bytes(),
            at: 0,
            open: Vec::new(),
            closing: false,
        }
    }

    pub fn depth(&self) -> usize {
        self.open.len()
    }

    /// The next token, or nothing at the end of a complete document.
    pub fn token(&mut self) -> Result<Option<Token>> {
        if std::mem::take(&mut self.closing) {
            self.open.pop();
            return Ok(Some(Token::Skipped));
        }
        let Some(&first) = self.data.get(self.at) else {
            return if self.open.is_empty() {
                Ok(None)
            } else {
                Err(Malformed)
            };
        };
        if first != b'<' {
            return Ok(Some(Token::Text(self.text(None, false)?)));
        }
        self.at += 1;
        Ok(Some(match self.peek()? {
            b'/' => {
                self.at += 1;
                self.end()?
            }
            b'?' => {
                self.at += 1;
                self.instruction()?
            }
            b'!' => {
                self.at += 1;
                self.declaration()?
            }
            _ => self.start()?,
        }))
    }

    fn peek(&self) -> Result<u8> {
        self.data.get(self.at).copied().ok_or(Malformed)
    }

    fn next(&mut self) -> Result<u8> {
        let byte = self.peek()?;
        self.at += 1;
        Ok(byte)
    }

    fn space(&mut self) {
        while matches!(self.data.get(self.at), Some(b' ' | b'\r' | b'\n' | b'\t')) {
            self.at += 1;
        }
    }

    /// Skip to the end of the next occurrence and return what is before it.
    fn until(&mut self, end: &[u8]) -> Result<&'a [u8]> {
        let rest = &self.data[self.at..];
        let found = find(rest, end).ok_or(Malformed)?;
        self.at += found + end.len();
        Ok(&rest[..found])
    }

    fn name(&mut self) -> Result<&'a str> {
        let start = self.at;
        while let Some(byte) = self.data.get(self.at) {
            let name = byte.is_ascii_alphanumeric()
                || !byte.is_ascii()
                || matches!(byte, b'_' | b':' | b'.' | b'-');
            if !name {
                return std::str::from_utf8(&self.data[start..self.at])
                    .ok()
                    .filter(|name| names::is_name(name))
                    .ok_or(Malformed);
            }
            self.at += 1;
        }
        Err(Malformed)
    }

    fn qualified(&mut self) -> Result<Name> {
        let name = self.name()?;
        match name.split_once(':') {
            Some((_, local)) if local.contains(':') => Err(Malformed),
            Some((prefix, local)) if !prefix.is_empty() && !local.is_empty() => {
                Ok((prefix.into(), local.into()))
            }
            _ => Ok((String::new(), name.into())),
        }
    }

    fn end(&mut self) -> Result<Token> {
        let name = self.qualified()?;
        self.space();
        if self.next()? != b'>' || self.open.last() != Some(&name) {
            return Err(Malformed);
        }
        self.open.pop();
        Ok(Token::Skipped)
    }

    fn start(&mut self) -> Result<Token> {
        let name = self.qualified()?;
        // XML itself binds these, so no declaration moves them.
        let bound =
            matches!(name.0.as_str(), "xml" | "xmlns") || (name.0.is_empty() && name.1 == "xmlns");
        let mut space = name.0.clone();
        loop {
            self.space();
            match self.peek()? {
                b'/' => {
                    self.at += 1;
                    if self.next()? != b'>' {
                        return Err(Malformed);
                    }
                    self.closing = true;
                    break;
                }
                b'>' => {
                    self.at += 1;
                    break;
                }
                _ => {}
            }
            let (prefix, local) = self.qualified()?;
            self.space();
            if self.next()? != b'=' {
                return Err(Malformed);
            }
            self.space();
            let quote = self.next()?;
            if !matches!(quote, b'"' | b'\'') {
                return Err(Malformed);
            }
            let value = self.text(Some(quote), false)?;
            let declared = match prefix.as_str() {
                "xmlns" => local == name.0,
                "" => local == "xmlns" && name.0.is_empty(),
                _ => false,
            };
            if declared && !bound {
                space = value;
            }
        }
        let local = name.1.clone();
        self.open.push(name);
        Ok(if self.open.len() == 1 {
            Token::Root { space, local }
        } else {
            Token::Skipped
        })
    }

    fn instruction(&mut self) -> Result<Token> {
        let target = self.name()?;
        self.space();
        let content = self.until(b"?>")?;
        if target == "xml" {
            let version = pseudo(content, b"version=");
            let encoding = pseudo(content, b"encoding=");
            if !matches!(version, b"" | b"1.0")
                || !(encoding.is_empty() || encoding.eq_ignore_ascii_case(b"utf-8"))
            {
                return Err(Malformed);
            }
        }
        Ok(Token::Skipped)
    }

    fn declaration(&mut self) -> Result<Token> {
        match self.next()? {
            b'-' => {
                if self.next()? != b'-' {
                    return Err(Malformed);
                }
                self.until(b"--")?;
                if self.next()? != b'>' {
                    return Err(Malformed);
                }
                Ok(Token::Skipped)
            }
            b'[' => {
                for expected in b"CDATA[" {
                    if self.next()? != *expected {
                        return Err(Malformed);
                    }
                }
                Ok(Token::Text(self.text(None, true)?))
            }
            _ => self.directive(),
        }
    }

    /// The rest of `<!DOCTYPE …>`, with the quotes, comments and nested
    /// declarations in it. Its first character is part of the keyword.
    fn directive(&mut self) -> Result<Token> {
        let mut quote = None;
        let mut depth = 0;
        loop {
            let byte = self.next()?;
            match quote {
                Some(open) if byte == open => quote = None,
                Some(_) => {}
                None => match byte {
                    b'>' if depth == 0 => return Ok(Token::Directive),
                    b'>' => depth -= 1,
                    b'\'' | b'"' => quote = Some(byte),
                    b'<' if self.data[self.at..].starts_with(b"!--") => {
                        self.at += 3;
                        self.until(b"-->")?;
                    }
                    b'<' => depth += 1,
                    _ => {}
                },
            }
        }
    }

    /// Text up to the quote, the next tag or the end of a CDATA section.
    fn text(&mut self, quote: Option<u8>, cdata: bool) -> Result<String> {
        let mut out = Vec::new();
        // The two bytes before this one. An entity separates them.
        let mut before = [0, 0];
        loop {
            let Some(&byte) = self.data.get(self.at) else {
                if cdata || quote.is_some() {
                    return Err(Malformed);
                }
                break;
            };
            if quote.is_none() && byte == b'>' && before == *b"]]" {
                if !cdata {
                    return Err(Malformed);
                }
                self.at += 1;
                out.truncate(out.len() - 2);
                break;
            }
            if byte == b'<' && !cdata {
                if quote.is_some() {
                    return Err(Malformed);
                }
                break;
            }
            self.at += 1;
            if quote == Some(byte) {
                break;
            }
            if byte == b'&' && !cdata {
                let c = self.entity()?;
                out.extend_from_slice(c.encode_utf8(&mut [0; 4]).as_bytes());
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
        String::from_utf8(out)
            .ok()
            .filter(|text| text.chars().all(allowed))
            .ok_or(Malformed)
    }

    fn entity(&mut self) -> Result<char> {
        let name = self.until(b";")?;
        let number = |digits: &[u8], radix| {
            let valid = !digits.is_empty() && digits.iter().all(|c| char::from(*c).is_digit(radix));
            let digits = std::str::from_utf8(digits).ok().filter(|_| valid)?;
            let code = u64::from_str_radix(digits, radix).ok()?;
            let code = u32::try_from(code)
                .ok()
                .filter(|code| *code <= 0x0010_ffff)?;
            Some(char::from_u32(code).unwrap_or(char::REPLACEMENT_CHARACTER))
        };
        match name {
            b"lt" => Some('<'),
            b"gt" => Some('>'),
            b"amp" => Some('&'),
            b"apos" => Some('\''),
            b"quot" => Some('"'),
            [b'#', b'x', digits @ ..] => number(digits, 16),
            [b'#', digits @ ..] => number(digits, 10),
            _ => None,
        }
        .ok_or(Malformed)
    }
}

fn allowed(c: char) -> bool {
    matches!(c, '\t' | '\n' | '\r' | ' '..='\u{fffd}' | '\u{10000}'..)
}

fn find(data: &[u8], what: &[u8]) -> Option<usize> {
    data.windows(what.len()).position(|part| part == what)
}

/// A quoted value of the XML declaration, read as loosely as the reference
/// does: a parameter without a quote after it is passed over.
fn pseudo<'a>(mut content: &'a [u8], parameter: &[u8]) -> &'a [u8] {
    while let Some(found) = find(content, parameter) {
        let Some((&quote, rest)) = content[found + parameter.len()..].split_first() else {
            break;
        };
        content = rest;
        if matches!(quote, b'\'' | b'"') {
            return content
                .iter()
                .position(|byte| *byte == quote)
                .map_or(b"", |end| &content[..end]);
        }
    }
    b""
}
