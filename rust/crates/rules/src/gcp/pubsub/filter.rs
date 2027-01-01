//! The filter language of subscriptions, which looks at the attributes of a
//! message: https://docs.cloud.google.com/pubsub/docs/subscription-message-filter
use super::Check;
use crate::gcp::rest::invalid;
use alloc::{boxed::Box, collections::BTreeMap, format, string::String, vec, vec::Vec};

/// The documented length. It bounds the depth and the work of everything below.
const MOST: usize = 256;

#[derive(Debug)]
pub enum Filter {
    All,
    Has(String),
    /// A key, a text and whether they must be equal.
    Is(String, String, bool),
    Prefix(String, String),
    Not(Box<Self>),
    And(Vec<Self>),
    Or(Vec<Self>),
}

impl Filter {
    pub fn parse(text: &str) -> Check<Self> {
        if text.len() > MOST {
            return Err(invalid(format!(
                "Subscription.filter is longer than {MOST} bytes."
            )));
        }
        if text.is_empty() {
            return Ok(Self::All);
        }
        let mut parser = Parser { text, at: 0 };
        parser.whole().map_err(|reason| {
            invalid(format!(
                "Subscription.filter is not valid: {reason} at byte {}.",
                parser.at
            ))
        })
    }

    pub fn matches(&self, attributes: &BTreeMap<String, String>) -> bool {
        match self {
            Self::All => true,
            Self::Has(key) => attributes.contains_key(key),
            Self::Is(key, want, equal) => (attributes.get(key) == Some(want)) == *equal,
            Self::Prefix(key, start) => attributes.get(key).is_some_and(|v| v.starts_with(start)),
            Self::Not(term) => !term.matches(attributes),
            Self::And(terms) => terms.iter().all(|t| t.matches(attributes)),
            Self::Or(terms) => terms.iter().any(|t| t.matches(attributes)),
        }
    }
}

/// A failure leaves the parser at the place that the refusal names.
type Step<T> = Result<T, &'static str>;

struct Parser<'a> {
    text: &'a str,
    at: usize,
}

fn in_name(c: u8) -> bool {
    c.is_ascii_alphanumeric() || matches!(c, b'-' | b'_')
}

impl Parser<'_> {
    fn rest(&self) -> &str {
        &self.text[self.at..]
    }

    fn space(&mut self) {
        let rest = self.rest();
        self.at += rest.len() - rest.trim_start_matches([' ', '\t', '\r', '\n']).len();
    }

    /// Skips a symbol after spaces, if it is next.
    fn take(&mut self, symbol: &str) -> bool {
        self.space();
        let next = self.rest().starts_with(symbol);
        if next {
            self.at += symbol.len();
        }
        next
    }

    fn need(&mut self, symbol: &str, reason: &'static str) -> Step<()> {
        if self.take(symbol) {
            Ok(())
        } else {
            Err(reason)
        }
    }

    /// Skips an operator, which no letter of a name follows.
    fn word(&mut self, name: &str) -> bool {
        let from = self.at;
        if self.take(name) && !self.rest().bytes().next().is_some_and(in_name) {
            return true;
        }
        self.at = from;
        false
    }

    fn whole(&mut self) -> Step<Filter> {
        let filter = self.expression()?;
        self.space();
        if self.rest().is_empty() {
            Ok(filter)
        } else {
            Err("unexpected text")
        }
    }

    /// Reads terms that are joined by one operator.
    fn expression(&mut self) -> Step<Filter> {
        let mut terms = vec![self.term()?];
        let mut either = None;
        loop {
            let or = if self.word("AND") {
                false
            } else if self.word("OR") {
                true
            } else {
                break;
            };
            if *either.get_or_insert(or) != or {
                return Err("AND and OR need parentheses when they are combined");
            }
            terms.push(self.term()?);
        }
        Ok(if either == Some(true) {
            Filter::Or(terms)
        } else {
            Filter::And(terms)
        })
    }

    fn term(&mut self) -> Step<Filter> {
        const PREFIX: &str = "hasPrefix takes attributes.KEY and a text";
        const CLOSING: &str = "a closing parenthesis is missing";
        if self.word("NOT") || self.take("-") {
            return Ok(Filter::Not(Box::new(self.term()?)));
        }
        if self.take("(") {
            let inside = self.expression()?;
            self.need(")", CLOSING)?;
            return Ok(inside);
        }
        if self.word("hasPrefix") {
            if !self.take("(") || !self.word("attributes") || !self.take(".") {
                return Err(PREFIX);
            }
            let key = self.key()?;
            self.need(",", PREFIX)?;
            let start = self.literal()?;
            self.need(")", CLOSING)?;
            return Ok(Filter::Prefix(key, start));
        }
        if !self.word("attributes") {
            return Err("a comparison of attributes is expected");
        }
        if self.take(":") {
            return Ok(Filter::Has(self.key()?));
        }
        self.need(".", "attributes needs :KEY or .KEY")?;
        let key = self.key()?;
        let equal = self.take("=");
        if !equal {
            self.need("!=", "a key needs = or !=")?;
        }
        Ok(Filter::Is(key, self.literal()?, equal))
    }

    /// Reads a name of letters, digits, hyphens and underscores, or a literal.
    fn key(&mut self) -> Step<String> {
        self.space();
        if self.rest().starts_with('"') {
            return self.literal();
        }
        let length = self.rest().bytes().take_while(|b| in_name(*b)).count();
        if length == 0 {
            return Err("a key is expected");
        }
        let key = self.rest()[..length].into();
        self.at += length;
        Ok(key)
    }

    /// Reads a text in double quotes with the escapes of a Go string, which has
    /// all that the language documents.
    fn literal(&mut self) -> Step<String> {
        self.space();
        let (bytes, length) = quoted(self.rest()).ok_or("a text in double quotes is expected")?;
        let text = String::from_utf8(bytes).map_err(|_| "the text is not valid UTF-8")?;
        self.at += length;
        Ok(text)
    }
}

/// The bytes that the text in double quotes at the start stands for, and its length.
fn quoted(text: &str) -> Option<(Vec<u8>, usize)> {
    let mut input = text.strip_prefix('"')?.bytes();
    let mut out = Vec::new();
    loop {
        let escape = match input.next()? {
            b'"' => return Some((out, text.len() - input.len())),
            b'\n' => return None,
            b'\\' => input.next()?,
            other => {
                out.push(other);
                continue;
            }
        };
        let (first, base, digits) = match escape {
            b'x' => (0, 16, 2),
            b'u' => (0, 16, 4),
            b'U' => (0, 16, 8),
            b'0'..=b'7' => (u32::from(escape - b'0'), 8, 2),
            _ => {
                out.push(match escape {
                    b'"' | b'\\' => escape,
                    b'a' => 7,
                    b'b' => 8,
                    b'f' => 12,
                    b'n' => b'\n',
                    b'r' => b'\r',
                    b't' => b'\t',
                    b'v' => 11,
                    _ => return None,
                });
                continue;
            }
        };
        let mut n = first;
        for _ in 0..digits {
            let digit = char::from(input.next()?).to_digit(base)?;
            n = n.checked_mul(base)?.checked_add(digit)?;
        }
        if matches!(escape, b'u' | b'U') {
            let c = char::from_u32(n)?;
            out.extend_from_slice(c.encode_utf8(&mut [0; 4]).as_bytes());
        } else {
            // Two of these may make one character, so the whole text is checked.
            out.push(u8::try_from(n).ok()?);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::string::ToString;

    #[test]
    fn operators_decide_by_attributes_and_refusals_name_the_place() {
        let attributes = [("a", "1"), ("b c", "é"), ("long", "abc")]
            .map(|(k, v)| (k.to_string(), v.to_string()))
            .into();
        for (text, expected) in [
            ("attributes:a", true),
            (r#"attributes.a="2""#, false),
            (r#"attributes.none!="2""#, true),
            ("NOT attributes:a", false),
            ("-attributes:none AND attributes:a", true),
            (
                r#"(attributes:none OR attributes:a) AND attributes."b c" = "\u00e9""#,
                true,
            ),
            (r#"attributes."b c" = "\xc3\251""#, true),
            (r#"hasPrefix(attributes.long,"ab")"#, true),
            (r#"hasPrefix(attributes.none,"")"#, false),
        ] {
            let filter = Filter::parse(text).unwrap();
            assert_eq!(filter.matches(&attributes), expected, "{text}");
        }
        for (text, reason) in [
            (
                "attributes:a AND attributes:a OR attributes:a",
                "AND and OR need parentheses when they are combined at byte 32",
            ),
            (
                "attributes:a and attributes:a",
                "unexpected text at byte 13",
            ),
            (
                "attributes.a = 1",
                "a text in double quotes is expected at byte 15",
            ),
            ("attributes", "attributes needs :KEY or .KEY at byte 10"),
            (
                "(attributes:a",
                "a closing parenthesis is missing at byte 13",
            ),
            (
                "hasPrefix(attributes.a)",
                "hasPrefix takes attributes.KEY and a text at byte 22",
            ),
            (
                r#"attributes.a = "\xff""#,
                "the text is not valid UTF-8 at byte 15",
            ),
            (
                " attribute",
                "a comparison of attributes is expected at byte 1",
            ),
        ] {
            assert_eq!(
                Filter::parse(text).unwrap_err().message,
                format!("Subscription.filter is not valid: {reason}."),
                "{text}"
            );
        }
        let full = format!("attributes:a{}", " ".repeat(244));
        assert!(Filter::parse(&full).is_ok());
        assert!(Filter::parse(&(full + " ")).is_err());
    }
}
