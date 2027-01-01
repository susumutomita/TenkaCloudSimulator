//! Sources in YAML with the place of each value. The places and the errors are
//! the ones of go.yaml.in/yaml/v3, which the service of the simulator had first.
use super::number;
use parse::{Event, Parser, What};
use scan::Problem;
use std::collections::BTreeSet;

mod parse;
mod scan;

#[derive(Clone, Copy, PartialEq, Debug)]
pub enum Kind {
    Scalar,
    List,
    Map,
    Alias,
}

#[derive(Debug)]
pub struct Node {
    pub kind: Kind,
    /// The short form, such as !!str.
    pub tag: String,
    pub value: String,
    pub anchor: Option<String>,
    pub line: i64,
    pub column: i64,
    /// The items, or the keys and values by turns.
    pub content: Vec<usize>,
}

/// The values of a source. They stand in one list, so that no depth of a source
/// needs a deep stack. The first one is the root.
pub type Nodes = Vec<Node>;

/// What a plain scalar means.
#[derive(Debug, PartialEq)]
pub enum Plain {
    Null,
    Bool(bool),
    Int(i64),
    /// An integer that needs 64 bits without a sign.
    Large,
    Double(f64),
    Merge,
    Text,
}

impl Plain {
    fn tag(&self) -> &'static str {
        match self {
            Self::Null => "!!null",
            Self::Bool(_) => "!!bool",
            Self::Int(_) | Self::Large => "!!int",
            Self::Double(_) => "!!float",
            Self::Merge => "!!merge",
            Self::Text => "!!str",
        }
    }
}

pub fn resolve(text: &str) -> Plain {
    match text {
        "" | "~" | "null" | "Null" | "NULL" => return Plain::Null,
        "true" | "True" | "TRUE" => return Plain::Bool(true),
        "false" | "False" | "FALSE" => return Plain::Bool(false),
        ".nan" | ".NaN" | ".NAN" => return Plain::Double(f64::NAN),
        ".inf" | ".Inf" | ".INF" | "+.inf" | "+.Inf" | "+.INF" => {
            return Plain::Double(f64::INFINITY);
        }
        "-.inf" | "-.Inf" | "-.INF" => return Plain::Double(f64::NEG_INFINITY),
        "<<" => return Plain::Merge,
        _ => {}
    }
    match text.as_bytes()[0] {
        b'.' => number::double(text).map_or(Plain::Text, Plain::Double),
        b'0'..=b'9' | b'+' | b'-' => numeric(&text.replace('_', "")),
        _ => Plain::Text,
    }
}

fn numeric(plain: &str) -> Plain {
    if let Some(n) = number::prefixed(plain) {
        return n.map_or(Plain::Large, Plain::Int);
    }
    if number::is_decimal(plain)
        && let Some(f) = number::double(plain)
    {
        return Plain::Double(f);
    }
    for (prefix, base) in [("0b", 2), ("0o", 8)] {
        if let Some(digits) = plain.strip_prefix(prefix) {
            if let Ok(n) = i64::from_str_radix(digits, base) {
                return Plain::Int(n);
            }
        } else if let Some(digits) = plain.strip_prefix('-').and_then(|p| p.strip_prefix(prefix))
            && !digits.starts_with(['+', '-'])
            && let Ok(n) = i64::from_str_radix(&format!("-{digits}"), base)
        {
            return Plain::Int(n);
        }
    }
    Plain::Text
}

const LONG: &str = "tag:yaml.org,2002:";

/// Reads a source. The text of an error is the whole reason.
pub fn read(source: &str) -> Result<Nodes, String> {
    let mut parser = Parser::new(source);
    let explain = |problem: Problem| match problem.line {
        0 => problem.text,
        line => format!("line {line}: {}", problem.text),
    };
    let mut nodes = Nodes::new();
    let mut open: Vec<usize> = Vec::new();
    let mut anchors = BTreeSet::new();
    loop {
        let event = parser.next().map_err(explain)?;
        match event.what {
            What::StreamStart | What::DocumentStart | What::Nothing => continue,
            What::StreamEnd => return Err("the source is empty".into()),
            What::DocumentEnd => break,
            What::SequenceEnd | What::MappingEnd => {
                open.pop();
                continue;
            }
            _ => {}
        }
        let at = nodes.len();
        if let Some(parent) = open.last() {
            nodes[*parent].content.push(at);
        }
        let node = node(event);
        match node.kind {
            Kind::Alias if !anchors.contains(&node.value) => {
                return Err(format!("unknown anchor '{}' referenced", node.value));
            }
            Kind::List | Kind::Map => open.push(at),
            _ => {}
        }
        anchors.extend(node.anchor.clone());
        nodes.push(node);
    }
    match parser.next() {
        Ok(event) if event.what == What::StreamEnd => Ok(nodes),
        _ => Err("the source has more than one YAML document".into()),
    }
}

fn text(bytes: Vec<u8>) -> String {
    String::from_utf8(bytes).unwrap_or_else(|e| String::from_utf8_lossy(e.as_bytes()).into_owned())
}

fn node(event: Event) -> Node {
    let (kind, default) = match event.what {
        What::SequenceStart => (Kind::List, "!!seq"),
        What::MappingStart => (Kind::Map, "!!map"),
        What::Alias => (Kind::Alias, ""),
        _ => (Kind::Scalar, if event.plain { "" } else { "!!str" }),
    };
    let mut anchor = event.anchor.map(text);
    let mut value = text(event.value);
    let given = text(event.tag);
    let tag = if !given.is_empty() && given != "!" {
        given
            .strip_prefix(LONG)
            .map_or(given.clone(), |name| format!("!!{name}"))
    } else if kind == Kind::Scalar && default.is_empty() {
        resolve(&value).tag().into()
    } else {
        default.into()
    };
    if kind == Kind::Alias {
        value = anchor.take().unwrap_or_default();
    }
    Node {
        kind,
        tag,
        value,
        anchor,
        line: event.start.line + 1,
        column: event.start.column + 1,
        content: Vec::new(),
    }
}
