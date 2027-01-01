//! The words, constants and signs of a statement.
use super::{MAX_TERMS, wire::Refusal};
use std::borrow::Cow;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Lexeme {
    End,
    Word,
    Name,
    Text,
    Integer,
    Number,
    Uuid,
    Blob,
    /// Any other character, by its first byte.
    Sign(u8),
}

#[derive(Clone, Debug)]
pub struct Token<'t> {
    pub kind: Lexeme,
    pub text: Cow<'t, str>,
}
impl Token<'_> {
    const END: Self = Self {
        kind: Lexeme::End,
        text: Cow::Borrowed(""),
    };
}

/// The rest of a text and the token before it. A copy is a place to go back to.
#[derive(Clone)]
pub struct Lexer<'t> {
    rest: &'t str,
    pub at: Token<'t>,
    /// Terms that the text may still have.
    pub left: usize,
}
impl<'t> Lexer<'t> {
    pub fn new(text: &'t str, left: usize) -> Result<Self, Refusal> {
        let mut lexer = Self {
            rest: text,
            at: Token::END,
            left,
        };
        lexer.advance()?;
        Ok(lexer)
    }

    pub fn advance(&mut self) -> Result<(), Refusal> {
        self.skip();
        if self.rest.is_empty() {
            self.at = Token::END;
            return Ok(());
        }
        self.left = self.left.checked_sub(1).ok_or_else(|| {
            Refusal::invalid(format!(
                "The simulator reads at most {MAX_TERMS} words, constants and signs in a statement or batch."
            ))
        })?;
        let text = self.rest.as_bytes();
        let first = text[0];
        if first == 0 {
            self.rest = &self.rest[1..];
            self.at = Token::END; // as at the end of a C string
            return Ok(());
        }
        if matches!(first, b'\'' | b'"') {
            return self.quoted(first);
        }
        if let Some(text) = self.rest.strip_prefix("$$") {
            let (text, rest) = text
                .split_once("$$")
                .ok_or_else(|| Refusal::syntax("A string has no end."))?;
            self.at = Token {
                kind: Lexeme::Text,
                text: Cow::Borrowed(text),
            };
            self.rest = rest;
            return Ok(());
        }
        let (kind, size) = if uuid(text) {
            (Lexeme::Uuid, 36)
        } else if first == b'0' && matches!(text.get(1), Some(b'x' | b'X')) {
            (Lexeme::Blob, 2 + run(&text[2..], u8::is_ascii_hexdigit))
        } else if let Some(size) = number(text) {
            let plain = !text[..size].iter().any(|c| b".eE".contains(c));
            (
                if plain {
                    Lexeme::Integer
                } else {
                    Lexeme::Number
                },
                size,
            )
        } else if let Some(size) = word(text) {
            (Lexeme::Word, size)
        } else {
            let double = matches!(text.get(..2), Some(b"<=" | b">=" | b"!="));
            let size = self.rest.chars().next().map_or(1, char::len_utf8);
            (Lexeme::Sign(first), if double { 2 } else { size })
        };
        let (taken, rest) = self.rest.split_at(size);
        self.at = Token {
            kind,
            text: Cow::Borrowed(if kind == Lexeme::Blob {
                &taken[2..]
            } else {
                taken
            }),
        };
        self.rest = rest;
        Ok(())
    }

    /// White space and comments. A comment may end with the text.
    fn skip(&mut self) {
        loop {
            self.rest = self.rest.trim_start_matches([' ', '\t', '\r', '\n']);
            let end = match self.rest.get(..2) {
                Some("--" | "//") => "\n",
                Some("/*") => "*/",
                _ => return,
            };
            self.rest = self.rest[2..].split_once(end).map_or("", |(_, rest)| rest);
        }
    }

    /// A string or a quoted name, in which the quote is doubled.
    fn quoted(&mut self, quote: u8) -> Result<(), Refusal> {
        let text = self.rest.as_bytes();
        let mut end = 1;
        let mut doubled = false;
        loop {
            match text.get(end) {
                None => {
                    return Err(Refusal::syntax("A string or a quoted name has no end."));
                }
                Some(c) if *c != quote => end += 1,
                Some(_) if text.get(end + 1) == Some(&quote) => {
                    doubled = true;
                    end += 2;
                }
                Some(_) => break,
            }
        }
        let inner = &self.rest[1..end];
        let (kind, pair, one) = match quote {
            b'\'' => (Lexeme::Text, "''", "'"),
            _ => (Lexeme::Name, "\"\"", "\""),
        };
        self.at = Token {
            kind,
            text: if doubled {
                Cow::Owned(inner.replace(pair, one))
            } else {
                Cow::Borrowed(inner)
            },
        };
        self.rest = &self.rest[end + 1..];
        Ok(())
    }
}

fn run(text: &[u8], of: fn(&u8) -> bool) -> usize {
    text.iter().take_while(|c| of(c)).count()
}

fn uuid(text: &[u8]) -> bool {
    text.get(..36).is_some_and(|text| {
        text.iter().enumerate().all(|(i, c)| match i {
            8 | 13 | 18 | 23 => *c == b'-',
            _ => c.is_ascii_hexdigit(),
        })
    })
}

/// The length of a number with an optional sign, fraction and exponent.
fn number(text: &[u8]) -> Option<usize> {
    let sign = usize::from(text[0] == b'-');
    let digits = run(&text[sign..], u8::is_ascii_digit);
    if digits == 0 {
        return None;
    }
    let mut size = sign + digits;
    if text.get(size) == Some(&b'.') {
        size += 1 + run(&text[size + 1..], u8::is_ascii_digit);
    }
    if matches!(text.get(size), Some(b'e' | b'E')) {
        let sign = usize::from(matches!(text.get(size + 1), Some(b'+' | b'-')));
        let digits = run(&text[size + 1 + sign..], u8::is_ascii_digit);
        if digits > 0 {
            size += 1 + sign + digits;
        }
    }
    Some(size)
}

fn word(text: &[u8]) -> Option<usize> {
    let sign = usize::from(text[0] == b'-');
    text.get(sign).filter(|c| c.is_ascii_alphabetic())?;
    Some(sign + run(&text[sign..], |c| c.is_ascii_alphanumeric() || *c == b'_'))
}
