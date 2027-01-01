//! The XML of a message in a request. Anything besides the two elements, their
//! text and comments is refused: attributes, other elements and directives.
use crate::storage::{Error, Result, refuse};
use tenka_sim_rules::azure::queue::{MAX_MESSAGE, MAX_REQUEST};

const XML: Error = refuse(400, "InvalidXmlDocument");
const SPACES: [char; 4] = [' ', '\r', '\n', '\t'];

/// The text of a message, or None for a request without a body, which an
/// update may be.
pub(super) fn text(body: &[u8], optional: bool) -> Result<Option<String>> {
    if body.is_empty() && optional {
        return Ok(None);
    }
    if body.len() > MAX_REQUEST {
        return Err(refuse(413, "RequestBodyTooLarge"));
    }
    let input = std::str::from_utf8(body).map_err(|_| XML)?;
    let out = Scan(input).document().ok_or(XML)?;
    if out.len() > MAX_MESSAGE {
        return Err(refuse(400, "RequestBodyTooLarge"));
    }
    Ok(Some(out))
}

struct Scan<'a>(&'a str);

impl<'a> Scan<'a> {
    fn take(&mut self, text: &str) -> bool {
        match self.0.strip_prefix(text) {
            Some(rest) => {
                self.0 = rest;
                true
            }
            None => false,
        }
    }

    /// The text before an end mark, which is taken too.
    fn until(&mut self, end: &str) -> Option<&'a str> {
        let (text, rest) = self.0.split_once(end)?;
        self.0 = rest;
        Some(text)
    }

    fn document(mut self) -> Option<String> {
        self.blank(true)?;
        if self.open("QueueMessage")? {
            return None;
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
        self.0.is_empty().then_some(text)
    }

    /// The start of an element, and whether it is its end too.
    fn open(&mut self, name: &str) -> Option<bool> {
        if !self.take("<") || !self.take(name) {
            return None;
        }
        self.0 = self.0.trim_start_matches(SPACES);
        if self.take(">") {
            return Some(false);
        }
        self.take("/>").then_some(true)
    }

    fn close(&mut self, name: &str) -> Option<()> {
        if !self.take("</") || !self.take(name) {
            return None;
        }
        self.0 = self.0.trim_start_matches(SPACES);
        self.take(">").then_some(())
    }

    /// Spaces and comments between elements, with XML declarations at the start.
    fn blank(&mut self, start: bool) -> Option<()> {
        loop {
            let mut text = String::new();
            self.content(&mut text)?;
            if !text.trim().is_empty() {
                return None;
            }
            if !start || !self.take("<?xml") {
                return Some(());
            }
            let declaration = self.until("?>")?;
            if !declaration.is_empty() && !declaration.starts_with(SPACES) {
                return None;
            }
            let version = value(declaration, "version=");
            let encoding = value(declaration, "encoding=");
            if !matches!(version, "" | "1.0")
                || !encoding.is_empty() && !encoding.eq_ignore_ascii_case("utf-8")
            {
                return None;
            }
        }
    }

    /// Text, CDATA sections and comments up to the next tag.
    fn content(&mut self, out: &mut String) -> Option<()> {
        loop {
            if self.take("<!--") {
                self.until("--")?;
                if !self.take(">") {
                    return None;
                }
            } else if self.take("<![CDATA[") {
                lines(self.until("]]>")?, out)?;
            } else {
                let end = self.0.find('<').unwrap_or(self.0.len());
                if end == 0 {
                    return Some(());
                }
                let (text, rest) = self.0.split_at(end);
                self.0 = rest;
                plain(text, out)?;
            }
        }
    }
}

/// The value of an attribute of an XML declaration, or "".
fn value<'a>(declaration: &'a str, name: &str) -> &'a str {
    let mut rest = declaration;
    while let Some((_, tail)) = rest.split_once(name) {
        if let Some(mark) = tail.chars().next().filter(|c| matches!(c, '\'' | '"')) {
            return tail[1..].split_once(mark).map_or("", |(value, _)| value);
        }
        let Some(first) = tail.chars().next() else {
            break;
        };
        rest = &tail[first.len_utf8()..];
    }
    ""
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
    }
}
