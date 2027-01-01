//! Pub/Sub subscription filter grammar, bounded by the 256-byte API limit.
//! Keep the original spelling in the spec, including spaces and escapes.
use super::{INVALID, Result, Value};

pub(super) struct Filter {
    pub text: String,
    expr: Expr,
}
enum Expr {
    All,
    Present(String),
    Equal(String, String, bool),
    Prefix(String, String),
    Not(Box<Self>),
    Group(Vec<Self>, bool),
}
impl Filter {
    pub fn parse(text: &str) -> Result<Self> {
        if text.len() > 256 {
            return Err(INVALID);
        }
        let mut parser = Parser(text);
        let expr = if text.is_empty() {
            Expr::All
        } else {
            parser.expression()?
        };
        parser.space();
        if !parser.0.is_empty() {
            return Err(INVALID);
        }
        Ok(Self {
            text: text.into(),
            expr,
        })
    }
    pub fn matches(&self, attrs: &Value) -> bool {
        self.expr.matches(attrs)
    }
}
impl Expr {
    fn matches(&self, a: &Value) -> bool {
        match self {
            Self::All => true,
            Self::Present(k) => a.get(k).is_some(),
            Self::Equal(k, v, equal) => (a[k].as_str() == Some(v.as_str())) == *equal,
            Self::Prefix(k, v) => a[k].as_str().is_some_and(|s| s.starts_with(v)),
            Self::Not(term) => !term.matches(a),
            Self::Group(terms, true) => terms.iter().any(|t| t.matches(a)),
            Self::Group(terms, false) => terms.iter().all(|t| t.matches(a)),
        }
    }
}
fn name(c: u8) -> bool {
    c.is_ascii_alphanumeric() || matches!(c, b'-' | b'_')
}
struct Parser<'a>(&'a str);
impl Parser<'_> {
    fn space(&mut self) {
        self.0 = self.0.trim_start_matches([' ', '\t', '\n', '\r']);
    }
    fn take(&mut self, symbol: &str) -> bool {
        self.space();
        if let Some(tail) = self.0.strip_prefix(symbol) {
            self.0 = tail;
            true
        } else {
            false
        }
    }
    fn word(&mut self, token: &str) -> bool {
        self.space();
        if let Some(rest) = self.0.strip_prefix(token)
            && !rest.bytes().next().is_some_and(name)
        {
            self.0 = rest;
            true
        } else {
            false
        }
    }
    fn need(&mut self, symbol: &str) -> Result<()> {
        self.take(symbol).then_some(()).ok_or(INVALID)
    }
    fn expression(&mut self) -> Result<Expr> {
        let mut terms = vec![self.term()?];
        let mut either = None;
        loop {
            let or = if self.word("OR") {
                true
            } else if self.word("AND") {
                false
            } else {
                break;
            };
            if either.is_some_and(|prev| prev != or) {
                return Err(INVALID);
            }
            either = Some(or);
            terms.push(self.term()?);
        }
        Ok(Expr::Group(terms, either.unwrap_or(false)))
    }
    fn term(&mut self) -> Result<Expr> {
        let mut negate = false;
        while self.word("NOT") || self.take("-") {
            negate = !negate
        }
        let term = if self.take("(") {
            let expr = self.expression()?;
            self.need(")")?;
            expr
        } else if self.word("hasPrefix") {
            self.need("(")?;
            if !self.word("attributes") {
                return Err(INVALID);
            }
            self.need(".")?;
            let key = self.key()?;
            self.need(",")?;
            let value = self.literal()?;
            self.need(")")?;
            Expr::Prefix(key, value)
        } else if self.word("attributes") {
            if self.take(":") {
                Expr::Present(self.key()?)
            } else {
                self.need(".")?;
                let key = self.key()?;
                let equal = self.take("=");
                if !equal {
                    self.need("!=")?
                }
                Expr::Equal(key, self.literal()?, equal)
            }
        } else {
            return Err(INVALID);
        };
        Ok(if negate {
            Expr::Not(Box::new(term))
        } else {
            term
        })
    }
    fn key(&mut self) -> Result<String> {
        self.space();
        if self.0.starts_with('"') {
            return self.literal();
        }
        let n = self.0.bytes().take_while(|&b| name(b)).count();
        if n == 0 {
            return Err(INVALID);
        }
        let (key, rest) = self.0.split_at(n);
        self.0 = rest;
        Ok(key.to_owned())
    }
    // Go's strconv.Unquote accepts octal and hexadecimal byte escapes.
    // Validate UTF-8 after joining all bytes, not per escape.
    fn literal(&mut self) -> Result<String> {
        self.need("\"")?;
        let mut input = self.0.bytes();
        let mut out = Vec::new();
        while let Some(c) = input.next() {
            match c {
                b'"' => {
                    self.0 = &self.0[self.0.len() - input.len()..];
                    return String::from_utf8(out).map_err(|_| INVALID);
                }
                b'\n' => return Err(INVALID),
                b'\\' => {
                    let escape = input.next().ok_or(INVALID)?;
                    let byte = match escape {
                        b'"' | b'\\' => escape,
                        b'a' => 7,
                        b'b' => 8,
                        b'f' => 12,
                        b'n' => 10,
                        b'r' => 13,
                        b't' => 9,
                        b'v' => 11,
                        b'x' | b'u' | b'U' | b'0'..=b'7' => {
                            let (mut n, base, count) = match escape {
                                b'x' => (0u32, 16, 2),
                                b'u' => (0, 16, 4),
                                b'U' => (0, 16, 8),
                                _ => (u32::from(escape - b'0'), 8, 2),
                            };
                            for _ in 0..count {
                                let digit = char::from(input.next().ok_or(INVALID)?)
                                    .to_digit(base)
                                    .ok_or(INVALID)?;
                                n = n * base + digit;
                            }
                            if matches!(escape, b'u' | b'U') {
                                let ch = char::from_u32(n).ok_or(INVALID)?;
                                out.extend_from_slice(ch.encode_utf8(&mut [0; 4]).as_bytes());
                                continue;
                            }
                            u8::try_from(n).map_err(|_| INVALID)?
                        }
                        _ => return Err(INVALID),
                    };
                    out.push(byte);
                }
                _ => out.push(c),
            }
        }
        Err(INVALID)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    #[test]
    fn filter_operators_and_literal_boundaries() {
        let attrs = json!({"a":"1","b c":"é","long":"abc"});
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
            assert_eq!(
                Filter::parse(text).unwrap().matches(&attrs),
                expected,
                "{text}"
            );
        }
        for text in [
            "attributes:a AND attributes:a OR attributes:a",
            "attributes:a and attributes:a",
            "attributes.a = 1",
            "attributes",
            "(attributes:a",
            "hasPrefix(attributes.a)",
            r#"attributes.a = "\xff""#,
            "attributes:a)",
        ] {
            assert!(Filter::parse(text).is_err(), "{text}");
        }
        let full = format!("attributes:a{}", " ".repeat(244));
        assert!(Filter::parse(&full).is_ok());
        assert!(Filter::parse(&(full + " ")).is_err());
    }
}
