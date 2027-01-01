#[path = "printable.rs"]
mod printable;
use super::evaluate::{equal_fold, lower};
use super::{Conditions, Policy, Statement};
use alloc::{collections::BTreeMap, format, string::String, vec, vec::Vec};

type Result<T> = core::result::Result<T, String>;
// Preserve decoder order for the first unknown field or type error.
type Fields = Vec<(String, Node)>;
pub enum Node {
    Bool,
    Number,
    Text(String),
    Object(Fields),
    Array(Vec<Node>),
    Null,
}

impl Node {
    fn kind(&self) -> &'static str {
        match self {
            Self::Bool => "bool",
            Self::Number => "number",
            Self::Text(_) => "string",
            Self::Array(_) => "array",
            Self::Object(_) => "object",
            Self::Null => "null",
        }
    }
    fn wrong_type(&self, target: &str) -> String {
        format!("json: cannot unmarshal {} into Go {target}", self.kind())
    }
}
fn invalid(msg: &str) -> String {
    msg.into()
}
fn string(node: Node, path: &str) -> Result<String> {
    match node {
        Node::Text(s) => Ok(s),
        Node::Null => Ok(String::new()),
        _ => Err(node.wrong_type(&format!("struct field {path} of type string"))),
    }
}

fn strings(node: Node, path: &str) -> Result<Vec<String>> {
    match node {
        Node::Array(items) => items.into_iter().map(|item| string(item, path)).collect(),
        Node::Text(_) | Node::Null => Ok(vec![string(node, path)?]),
        _ => Err(node.wrong_type(&format!("struct field {path} of type []string"))),
    }
}

fn resource_variables_supported(mut pattern: &str) -> bool {
    while let Some((_, suffix)) = pattern.split_once("${") {
        let Some((name, rest)) = suffix.split_once('}') else {
            return false;
        };
        if !equal_fold(name, "aws:userid") {
            return false;
        }
        pattern = rest;
    }
    true
}

fn variable_supported(pattern: &str) -> bool {
    !lower(pattern).replace("${aws:userid}", "").contains("${")
}
fn supported(key: &str) -> bool {
    let key = lower(key);
    matches!(
        key.as_str(),
        "aws:userid" | "iam:passedtoservice" | "iam:permissionsboundary" | "iam:policyarn"
    ) || key.len() <= 256
        && [
            "aws:resourcetag/",
            "aws:requesttag/",
            "ec2:resourcetag/",
            "ssm:resourcetag/",
        ]
        .iter()
        .any(|prefix| key.starts_with(prefix) && key.len() > prefix.len())
}

fn conditions(node: Node, path: &str) -> Result<Conditions> {
    let Node::Object(ops) = node else {
        return Err(invalid("Condition must be an object"));
    };
    let mut out = Conditions::new();
    for (op, node) in ops {
        let Node::Object(terms) = node else {
            return Err(invalid("condition operator requires an object"));
        };
        let mut entries = BTreeMap::new();
        for (key, node) in terms {
            if matches!(node, Node::Null) {
                return Err(invalid("null condition value"));
            }
            entries.insert(key, strings(node, path)?);
        }
        out.insert(op, entries);
    }
    if out.is_empty() {
        return Err(invalid("empty Condition is unsupported"));
    }
    if out.len() > 4 {
        return Err(invalid("unsupported condition count"));
    }
    for (op, terms) in &out {
        if !matches!(
            op.as_str(),
            "StringEquals" | "StringLike" | "ArnLike" | "ArnEquals"
        ) {
            return Err(invalid(&format!("unsupported condition operator {op}")));
        }
        if !(1..=16).contains(&terms.len()) {
            return Err(invalid("invalid condition key count"));
        }
        for (key, values) in terms {
            if !supported(key) {
                return Err(invalid("unsupported or repeated condition key"));
            }
            if !(1..=16).contains(&values.len()) {
                return Err(invalid("invalid condition values"));
            }
            for value in values {
                if value.len() > 1024 || value.contains('\0') {
                    return Err(invalid("invalid condition value"));
                }
                if !variable_supported(value) {
                    return Err(invalid("unsupported policy variable"));
                }
                if op.starts_with("Arn") {
                    let parts: Vec<_> = value.splitn(6, ':').collect();
                    if parts.len() != 6 || parts[..5].iter().any(|s| s.contains('$')) {
                        return Err(invalid(&format!(
                            "{op} needs an ARN of six parts, each of which can have wildcards"
                        )));
                    }
                }
            }
        }
    }
    Ok(out)
}

// Go quotes unknown field names with %q. ASCII control bytes use named
// escapes or two hex digits. Other nonprinting runes use fixed-width hex.
pub fn quoted_key(key: &str) -> String {
    use core::fmt::Write;
    let mut out = String::from("\"");
    for c in key.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\x07' => out.push_str(r"\a"),
            '\x08' => out.push_str(r"\b"),
            '\t' => out.push_str(r"\t"),
            '\n' => out.push_str(r"\n"),
            '\x0b' => out.push_str(r"\v"),
            '\x0c' => out.push_str(r"\f"),
            '\r' => out.push_str(r"\r"),
            c if c.is_ascii_control() => write!(out, "\\x{:02x}", c as u32).unwrap(),
            c if c.is_ascii() || printable::printable(c) => out.push(c),
            c if (c as u32) <= 0xffff => write!(out, "\\u{:04x}", c as u32).unwrap(),
            c => write!(out, "\\U{:08x}", c as u32).unwrap(),
        }
    }
    out.push('"');
    out
}

// encoding/json keeps the first ordinary decoding error, but custom
// unmarshallers (Statements, StringList and Condition) fail immediately.
#[derive(Default)]
struct Deferred(Option<String>);
impl Deferred {
    fn remember(&mut self, error: String) {
        self.0.get_or_insert(error);
    }
    fn unknown(&mut self, key: &str) {
        self.remember(format!("json: unknown field {}", quoted_key(key)));
    }
    // Null leaves a Go string field unchanged. Simple-fold aliases can
    // select the same field without being duplicate lowercase keys.
    fn text(&mut self, target: &mut String, value: Node, path: &str) {
        if !matches!(value, Node::Null) {
            match string(value, path) {
                Ok(s) => *target = s,
                Err(e) => self.remember(e),
            }
        }
    }
    fn finish(self) -> Result<()> {
        match self.0 {
            Some(err) => Err(err),
            None => Ok(()),
        }
    }
}

// encoding/json also recognizes names in the same Unicode simple-fold class.
fn field(key: &str) -> &'static str {
    [
        "version",
        "statement",
        "boundary",
        "sid",
        "effect",
        "action",
        "resource",
        "condition",
    ]
    .into_iter()
    .find(|name| equal_fold(key, name))
    .unwrap_or_default()
}

fn statements(node: Node, path: &str) -> Result<Option<Vec<Statement>>> {
    let nodes = match node {
        Node::Null => return Ok(None),
        Node::Array(items) => items,
        Node::Object(_) => vec![node],
        _ => return Err(node.wrong_type(&format!("struct field {path} of type []core.Statement"))),
    };
    let mut result = Vec::with_capacity(nodes.len());
    let mut errors = Deferred::default();
    for item in nodes {
        let fields = match item {
            Node::Object(fields) => fields,
            Node::Null => Vec::new(),
            _ => {
                errors.remember(
                    item.wrong_type(&format!("struct field {path} of type core.Statement")),
                );
                continue;
            }
        };
        let mut statement = Statement {
            sid: String::new(),
            effect: String::new(),
            action: Vec::new(),
            resource: Vec::new(),
            condition: Conditions::new(),
        };
        for (key, value) in fields {
            match field(&key) {
                "sid" => errors.text(&mut statement.sid, value, &format!("{path}.Sid")),
                "effect" => errors.text(&mut statement.effect, value, &format!("{path}.Effect")),
                "action" => statement.action = strings(value, &format!("{path}.Action"))?,
                "resource" => statement.resource = strings(value, &format!("{path}.Resource"))?,
                "condition" => {
                    statement.condition = conditions(value, &format!("{path}.Condition"))?
                }
                _ => errors.unknown(&key),
            }
        }
        result.push(statement);
    }
    errors.finish()?;
    Ok(Some(result))
}

fn decode(root: Node, role: bool) -> Result<Policy> {
    let fields = match root {
        Node::Null => Vec::new(),
        Node::Object(fields) => fields,
        _ => {
            return Err(root.wrong_type(if role {
                "value of type core.Policy"
            } else {
                "value of type struct { Version string; Statement core.Statements }"
            }));
        }
    };
    let prefix = if role { "Policy" } else { "" };
    let mut errors = Deferred::default();
    let mut policy = Policy {
        version: String::new(),
        statement: None,
        boundary: None,
    };
    for (key, value) in fields {
        match field(&key) {
            "version" => errors.text(&mut policy.version, value, &format!("{prefix}.Version")),
            "statement" => policy.statement = statements(value, &format!("{prefix}.Statement"))?,
            "boundary" if role => policy.boundary = statements(value, "Policy.Boundary")?,
            _ => errors.unknown(&key),
        }
    }
    errors.finish()?;
    Ok(policy)
}

fn check(statement: &Statement) -> Result<()> {
    let Statement {
        effect,
        resource,
        action,
        ..
    } = statement;
    if !matches!(effect.as_str(), "Allow" | "Deny") {
        return Err(invalid("Effect must be Allow or Deny"));
    }
    if resource.iter().any(|v| !resource_variables_supported(v)) {
        return Err(invalid("unsupported resource policy variable"));
    }
    if action.iter().any(|v| v.contains("${")) {
        return Err(invalid("policy variables are unsupported in Action"));
    }
    for list in [action, resource] {
        if !(1..=100).contains(&list.len()) {
            return Err(invalid("Action and Resource require 1–100 values"));
        }
        if list.iter().any(|v| !(1..=1024).contains(&v.len())) {
            return Err(invalid("policy patterns must be 1–1024 bytes"));
        }
    }

    Ok(())
}

pub fn validate(root: Node, role: bool) -> Result<Policy> {
    let policy =
        decode(root, role).map_err(|reason| format!("unsupported or invalid policy: {reason}"))?;
    let statements = policy.statement.as_deref().unwrap_or_default();
    let boundary = policy.boundary.as_deref().unwrap_or_default();
    if policy.version != "2012-10-17"
        || statements.len() > 100
        || boundary.len() > 100
        || (policy.boundary.is_some() && boundary.is_empty())
        || (policy.boundary.is_none() && statements.is_empty())
    {
        return Err(invalid(
            "use Version 2012-10-17 and 1–100 identity-policy statements",
        ));
    }
    for statement in statements.iter().chain(boundary) {
        check(statement)?;
    }
    Ok(policy)
}

#[cfg(any(feature = "aws", feature = "gcp"))]
pub(crate) fn is_printable(c: char) -> bool {
    printable::printable(c)
}

#[test]
fn unknown_field_non_printing_bytes() {
    assert_eq!(quoted_key("A\u{a0}B\u{1}"), r#""A\u00a0B\x01""#);
}
