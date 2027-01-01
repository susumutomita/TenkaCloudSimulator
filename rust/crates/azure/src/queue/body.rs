//! The XML of a message in a request. Anything besides the two elements, their
//! text and comments is refused: attributes, other elements and directives.
use crate::storage::{Error, Result, refuse};
use tenka_sim_rules::azure::queue::{MAX_MESSAGE, MAX_REQUEST};

const XML: Error = refuse(400, "InvalidXmlDocument");
const LARGE: Error = refuse(413, "RequestBodyTooLarge");

fn space(b: &u8) -> bool {
    matches!(b, b' ' | b'\r' | b'\n' | b'\t')
}

/// The text of a message, or None for a request without a body, which an
/// update may be.
pub(super) fn text(body: &[u8], optional: bool) -> Result<Option<String>> {
    if body.is_empty() && optional {
        return Ok(None);
    }
    let rest = &body[..body.len().min(MAX_REQUEST + 1)];
    let limited = rest.len() > MAX_REQUEST;
    let out = Scan { rest, limited }.document()?;
    if out.len() > MAX_MESSAGE {
        return Err(refuse(400, "RequestBodyTooLarge"));
    }
    Ok(Some(out))
}

struct Scan<'a> {
    rest: &'a [u8],
    /// The body went on after this, so what reaches its end is too large.
    limited: bool,
}

impl<'a> Scan<'a> {
    fn take(&mut self, text: &str) -> bool {
        match self.rest.strip_prefix(text.as_bytes()) {
            Some(rest) => {
                self.rest = rest;
                true
            }
            None => false,
        }
    }

    /// The bytes before an end mark, which is taken too.
    fn until(&mut self, end: &str) -> Result<&'a [u8]> {
        let size = end.len();
        let at = self
            .rest
            .windows(size)
            .position(|bytes| bytes == end.as_bytes())
            .ok_or(XML)?;
        let text = &self.rest[..at];
        self.rest = &self.rest[at + size..];
        Ok(text)
    }

    /// After each tag, text and comment.
    fn within(&self) -> Result<()> {
        if self.limited && self.rest.is_empty() {
            return Err(LARGE);
        }
        Ok(())
    }

    fn document(mut self) -> Result<String> {
        self.blank(true)?;
        if self.open("QueueMessage")? {
            return Err(XML);
        }
        self.blank(false)?;
        let mut text = String::new();
        if !self.open("MessageText")? {
            self.content(&mut text)?;
            self.close("MessageText")?;
        }
        self.blank(false)?;
        self.close("QueueMessage")?;
        self.blank(false)?;
        if self.rest.is_empty() {
            Ok(text)
        } else {
            Err(XML)
        }
    }

    /// The start of an element, and whether it is its end too.
    fn open(&mut self, name: &str) -> Result<bool> {
        if !self.take("<") || !self.take(name) {
            return Err(XML);
        }
        self.skip();
        let empty = self.take("/>");
        if !empty && !self.take(">") {
            return Err(XML);
        }
        self.within()?;
        Ok(empty)
    }

    fn close(&mut self, name: &str) -> Result<()> {
        if !self.take("</") || !self.take(name) {
            return Err(XML);
        }
        self.skip();
        if !self.take(">") {
            return Err(XML);
        }
        self.within()
    }

    fn skip(&mut self) {
        let end = self.rest.iter().position(|b| !space(b));
        self.rest = &self.rest[end.unwrap_or(self.rest.len())..];
    }

    /// Spaces and comments between elements, with XML declarations at the start.
    fn blank(&mut self, start: bool) -> Result<()> {
        loop {
            let mut text = String::new();
            self.content(&mut text)?;
            if !text.trim().is_empty() {
                return Err(XML);
            }
            if !start || !self.take("<?xml") {
                return Ok(());
            }
            let declaration = self.until("?>")?;
            if declaration.first().is_some_and(|b| !space(b)) {
                return Err(XML);
            }
            let version = value(declaration, b"version=");
            let encoding = value(declaration, b"encoding=");
            if !matches!(version, b"" | b"1.0")
                || !encoding.is_empty() && !encoding.eq_ignore_ascii_case(b"utf-8")
            {
                return Err(XML);
            }
            self.within()?;
        }
    }

    /// Text, CDATA sections and comments up to the next tag.
    fn content(&mut self, out: &mut String) -> Result<()> {
        loop {
            if self.take("<!--") {
                self.until("--")?;
                if !self.take(">") {
                    return Err(XML);
                }
            } else if self.take("<![CDATA[") {
                lines(utf8(self.until("]]>")?)?, out).ok_or(XML)?;
            } else {
                let end = self.rest.iter().position(|b| *b == b'<');
                let end = end.unwrap_or(self.rest.len());
                if end == 0 {
                    return Ok(());
                }
                let (text, rest) = self.rest.split_at(end);
                self.rest = rest;
                plain(utf8(text)?, out).ok_or(XML)?;
            }
            self.within()?;
        }
    }
}

fn utf8(text: &[u8]) -> Result<&str> {
    std::str::from_utf8(text).map_err(|_| XML)
}

/// The value of an attribute of an XML declaration, or "".
fn value<'a>(declaration: &'a [u8], name: &[u8]) -> &'a [u8] {
    let mut rest = declaration;
    while let Some(at) = rest.windows(name.len()).position(|bytes| bytes == name) {
        let tail = &rest[at + name.len()..];
        let Some((mark, text)) = tail.split_first() else {
            break;
        };
        if matches!(mark, b'\'' | b'"') {
            let end = text.iter().position(|b| b == mark);
            return end.map_or(b"", |end| &text[..end]);
        }
        rest = text;
    }
    b""
}

/// Text with its character references.
fn plain(text: &str, out: &mut String) -> Option<()> {
    if text.contains("]]>") {
        return None;
    }
    let mut parts = text.split('&');
    lines(parts.next()?, out)?;
    for part in parts {
        let (name, rest) = part.split_once(';')?;
        let c = match name {
            "lt" => '<',
            "gt" => '>',
            "amp" => '&',
            "apos" => '\'',
            "quot" => '"',
            _ => {
                let digits = name.strip_prefix('#')?;
                let (digits, base) = match digits.strip_prefix('x') {
                    Some(hex) => (hex, 16),
                    None => (digits, 10),
                };
                if !digits.chars().all(|c| c.is_digit(base)) {
                    return None;
                }
                let code = u32::from_str_radix(digits, base).ok()?;
                if code > 0x10ffff {
                    return None;
                }
                // Half of a surrogate pair has no character of its own.
                char::from_u32(code).unwrap_or('\u{fffd}')
            }
        };
        out.push(allowed(c)?);
        lines(rest, out)?;
    }
    Some(())
}

/// Every line break becomes one line feed.
fn lines(text: &str, out: &mut String) -> Option<()> {
    let mut previous = ' ';
    for c in text.chars() {
        let c = allowed(c)?;
        if c == '\r' {
            out.push('\n');
        } else if !(c == '\n' && previous == '\r') {
            out.push(c);
        }
        previous = c;
    }
    Some(())
}

fn allowed(c: char) -> Option<char> {
    matches!(c, '\t' | '\n' | '\r' | '\u{20}'..='\u{fffd}' | '\u{10000}'..).then_some(c)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn only_one_text_is_a_message() {
        let read = |body: &str| text(body.as_bytes(), false).map(|t| t.unwrap());
        for (body, want) in [
            (
                "<QueueMessage><MessageText>a &lt;&#x41;&#10;\r\nb</MessageText></QueueMessage>",
                "a <A\n\nb",
            ),
            (
                "<?xml version='1.0' encoding=\"UTF-8\"?>\n<QueueMessage >\n<MessageText><![CDATA[<&]]><!-- x -->y</MessageText >\n</QueueMessage>\n<!-- end -->",
                "<&y",
            ),
            ("<QueueMessage><MessageText/></QueueMessage>", ""),
        ] {
            assert_eq!(read(body).unwrap(), want);
        }
        for body in [
            "",
            " ",
            "text",
            "<QueueMessage/>",
            "<QueueMessage></QueueMessage>",
            "<QueueMessage>x<MessageText>a</MessageText></QueueMessage>",
            "<QueueMessage><MessageText a='b'>a</MessageText></QueueMessage>",
            "<QueueMessage><MessageText>a<b/></MessageText></QueueMessage>",
            "<QueueMessage><MessageText>a</MessageText><MessageText/></QueueMessage>",
            "<QueueMessage><MessageText>&nbsp;</MessageText></QueueMessage>",
            "<QueueMessage><MessageText>a]]></MessageText></QueueMessage>",
            "<QueueMessage><MessageText>a\u{1}</MessageText></QueueMessage>",
            "<QueueMessage><?xml?><MessageText>a</MessageText></QueueMessage>",
            "<!DOCTYPE x><QueueMessage><MessageText>a</MessageText></QueueMessage>",
            "<?xml version='1.1'?><QueueMessage><MessageText>a</MessageText></QueueMessage>",
            "<QueueMessage><MessageText>a</MessageText></QueueMessage>b",
            "<QueueMessage><MessageText>a",
        ] {
            assert_eq!(read(body).unwrap_err().code, "InvalidXmlDocument", "{body}");
        }
        let long = |n| {
            format!(
                "<QueueMessage><MessageText>{}</MessageText></QueueMessage>",
                "x".repeat(n)
            )
        };
        assert!(read(&long(MAX_MESSAGE)).is_ok());
        assert_eq!(
            read(&long(MAX_MESSAGE + 1)).unwrap_err().code,
            "RequestBodyTooLarge"
        );
        assert_eq!(text(b"", true).unwrap(), None);
        // A comment may hold any bytes, a text may not.
        let bytes = |before: &[u8], after: &[u8]| [before, b"\xff", after].concat();
        let comment = bytes(
            b"<!--",
            b"--><QueueMessage><MessageText>a</MessageText></QueueMessage>",
        );
        assert_eq!(text(&comment, false).unwrap().unwrap(), "a");
        let inside = bytes(
            b"<QueueMessage><MessageText>",
            b"</MessageText></QueueMessage>",
        );
        assert_eq!(text(&inside, false).unwrap_err().code, "InvalidXmlDocument");
        // What is cut off inside a tag is no document, and the rest too large.
        for (spaces, code) in [
            (MAX_REQUEST + 1, "RequestBodyTooLarge"),
            (MAX_REQUEST - 2, "InvalidXmlDocument"),
        ] {
            let body = format!("{}<QueueMessage>", " ".repeat(spaces));
            assert_eq!(text(body.as_bytes(), false).unwrap_err().code, code);
        }
    }
}
