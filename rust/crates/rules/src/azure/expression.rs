//! Azure Resource Manager / Policy and Logic Apps syntax, before evaluation.
//! The caller removes the surrounding brackets or workflow @ marker.
#[path = "expression/evaluate.rs"]
pub mod evaluate;
use alloc::{
    format,
    string::{String, ToString},
    vec::Vec,
};

pub const MAX_LENGTH: usize = 24576;
const MAX_NESTING: usize = 64;
const MAX_NODES: usize = 4096;

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Dialect {
    Template,
    Workflow,
}

#[derive(Debug, PartialEq)]
pub enum Value {
    Text(String),
    Integer(i64),
    Decimal(f64),
    Boolean(bool),
    Null,
    Call { name: String, args: Vec<Node> },
}

#[derive(Debug, PartialEq)]
pub struct Node {
    pub value: Value,
    pub path: Vec<Access>,
}

#[derive(Debug, PartialEq)]
pub struct Access {
    pub key: Node,
    pub safe: bool,
}

impl Node {
    pub fn visit(&self, f: &mut impl FnMut(&Node)) {
        f(self);
        if let Value::Call { args, .. } = &self.value {
            for arg in args {
                arg.visit(f);
            }
        }
        for access in &self.path {
            access.key.visit(f);
        }
    }

    /// Never include evaluated values in errors.
    pub fn shown(&self) -> String {
        if self.path.is_empty() {
            match &self.value {
                Value::Text(s) => return excerpt(s),
                Value::Integer(n) => return n.to_string(),
                _ => {}
            }
        }
        "(computed)".into()
    }
}

fn excerpt(text: &str) -> String {
    if text.len() <= 200 {
        return text.into();
    }
    format!("{}...", &text[..text.floor_char_boundary(200)])
}

struct Parser<'a> {
    text: &'a str,
    at: usize,
    nodes: usize,
    dialect: Dialect,
}

pub fn parse(text: &str, dialect: Dialect) -> Result<Node, String> {
    if text.len() > MAX_LENGTH {
        return Err(format!("The expression exceeds {MAX_LENGTH} characters."));
    }
    let mut p = Parser {
        text,
        at: 0,
        nodes: 0,
        dialect,
    };
    let node = p.expression(0)?;
    p.space();
    if p.peek().is_some() {
        return Err(p.unexpected());
    }
    Ok(node)
}

impl Parser<'_> {
    fn peek(&self) -> Option<u8> {
        self.text.as_bytes().get(self.at).copied()
    }
    fn space(&mut self) {
        while matches!(self.peek(), Some(b' ' | b'\t' | b'\r' | b'\n')) {
            self.at += 1;
        }
    }
    fn take(&mut self, c: u8) -> bool {
        self.space();
        if self.peek() != Some(c) {
            return false;
        }
        self.at += 1;
        true
    }
    fn unexpected(&self) -> String {
        let text = excerpt(self.text);
        match self.peek() {
            None => format!("The expression '{text}' ends unexpectedly."),
            Some(c) => format!(
                "The expression '{text}' is not valid: unexpected character '{}' at position {}.",
                char::from(c),
                self.at
            ),
        }
    }
    fn count(&mut self) -> Result<(), String> {
        self.nodes += 1;
        if self.nodes > MAX_NODES {
            return Err(format!("The expression has more than {MAX_NODES} parts."));
        }
        Ok(())
    }
    fn expression(&mut self, depth: usize) -> Result<Node, String> {
        if depth > MAX_NESTING {
            return Err(format!(
                "The expression nests deeper than {MAX_NESTING} levels."
            ));
        }
        self.space();
        let value = match self.peek() {
            Some(b'\'') => {
                let text = self.quoted()?;
                self.count()?;
                Value::Text(text)
            }
            Some(b'+' | b'-' | b'0'..=b'9') => {
                let value = self.number()?;
                self.count()?;
                value
            }
            Some(b'_' | b'a'..=b'z' | b'A'..=b'Z') => self.call(depth)?,
            _ => return Err(self.unexpected()),
        };
        let mut path = Vec::new();
        loop {
            let safe = self.dialect == Dialect::Workflow && self.take(b'?');
            let key = if self.take(b'.') {
                let start = self.at;
                while self
                    .peek()
                    .is_some_and(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'$'))
                {
                    self.at += 1;
                }
                if self.at == start {
                    return Err(self.unexpected());
                }
                self.count()?;
                Node {
                    value: Value::Text(self.text[start..self.at].into()),
                    path: Vec::new(),
                }
            } else if self.take(b'[') {
                let key = self.expression(depth + 1)?;
                if !self.take(b']') {
                    return Err(self.unexpected());
                }
                key
            } else if safe {
                return Err(self.unexpected());
            } else {
                break;
            };
            path.push(Access { key, safe });
        }
        Ok(Node { value, path })
    }
    fn quoted(&mut self) -> Result<String, String> {
        self.at += 1;
        let mut out = String::new();
        while let Some(n) = self.text[self.at..].find('\'') {
            out.push_str(&self.text[self.at..self.at + n]);
            self.at += n + 1;
            if self.peek() != Some(b'\'') {
                return Ok(out);
            }
            out.push('\'');
            self.at += 1;
        }
        Err(format!(
            "The expression '{}' has an unterminated string.",
            excerpt(self.text)
        ))
    }
    fn number(&mut self) -> Result<Value, String> {
        let start = self.at;
        self.at += 1;
        while self.peek().is_some_and(|b| {
            b.is_ascii_digit()
                || self.dialect == Dialect::Workflow && matches!(b, b'.' | b'e' | b'E')
        }) {
            self.at += 1;
        }
        let text = &self.text[start..self.at];
        if let Ok(n) = text.parse() {
            return Ok(Value::Integer(n));
        }
        if self.dialect == Dialect::Workflow
            && let Ok(n) = text.parse::<f64>()
            && n.is_finite()
        {
            return Ok(Value::Decimal(n));
        }
        Err(format!(
            "The expression '{}' has an invalid number '{}'.",
            excerpt(self.text),
            excerpt(text)
        ))
    }
    fn call(&mut self, depth: usize) -> Result<Value, String> {
        let start = self.at;
        while self
            .peek()
            .is_some_and(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'.'))
        {
            self.at += 1;
        }
        let raw = &self.text[start..self.at];
        let name = raw.to_ascii_lowercase();
        self.count()?;
        if !self.take(b'(') {
            if self.dialect == Dialect::Workflow {
                match name.as_str() {
                    "true" | "false" => return Ok(Value::Boolean(name == "true")),
                    "null" => return Ok(Value::Null),
                    _ => {}
                }
            }
            return Err(format!(
                "The expression '{}' is not valid: '{}' is not followed by its parameters.",
                excerpt(self.text),
                excerpt(raw)
            ));
        }
        let mut args = Vec::new();
        if !self.take(b')') {
            loop {
                args.push(self.expression(depth + 1)?);
                if self.take(b')') {
                    break;
                }
                if !self.take(b',') {
                    return Err(self.unexpected());
                }
            }
        }
        Ok(Value::Call { name, args })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn dialects_and_safe_diagnostics() {
        let text = "NS.F('it''s', -2, true, null, 1.5)?['key']?.$value";
        assert!(parse(text, Dialect::Template).is_err());
        let node = parse(text, Dialect::Workflow).unwrap();
        assert_eq!(node.shown(), "(computed)");
        assert!(node.path.iter().all(|p| p.safe));
        let mut shown = Vec::new();
        node.visit(&mut |n| shown.push(n.shown()));
        assert_eq!(
            shown,
            [
                "(computed)",
                "it's",
                "-2",
                "(computed)",
                "(computed)",
                "(computed)",
                "key",
                "$value"
            ]
        );
        assert!(matches!(node.value,Value::Call{name,..} if name=="ns.f"));
        for bad in [
            "f(1,)",
            "f().",
            "f()[0",
            "f()?",
            "'open",
            "1e999",
            "true extra",
        ] {
            assert!(parse(bad, Dialect::Workflow).is_err());
        }
    }
    #[test]
    fn limits_apply_to_bytes_calls_and_access_keys() {
        for (n, valid) in [(64, true), (65, false)] {
            let input = format!("{}1{}", "f(".repeat(n), ")".repeat(n));
            assert_eq!(parse(&input, Dialect::Template).is_ok(), valid);
        }
        for (n, valid) in [(4095, true), (4096, false)] {
            let input = format!("f(){}", ".x".repeat(n));
            assert_eq!(parse(&input, Dialect::Template).is_ok(), valid);
        }
        let exact = format!("'{}'", "é".repeat((MAX_LENGTH - 2) / 2));
        assert!(parse(&exact, Dialect::Template).is_ok());
        assert!(parse(&(exact + " "), Dialect::Template).is_err());
        assert_eq!(excerpt(&"あ".repeat(100)).len(), 201);
    }
}
