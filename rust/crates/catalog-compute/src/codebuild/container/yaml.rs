//! The nodes of one YAML document as a buildspec needs them: the spelling of a
//! scalar, whether it is null, and the order of a mapping. Aliases stay
//! aliases, because no key of a buildspec accepts one.
use regex::Regex;
use std::sync::LazyLock;
use yaml_rust2::{
    parser::{Event, Parser, Tag},
    scanner::TScalarStyle,
};

// Far above a real buildspec, and far below the depth that exhausts a stack.
const DEPTH: usize = 1000;

#[derive(Debug, PartialEq)]
pub enum Kind {
    Scalar {
        text: String,
        null: bool,
        /// Whether its tag is that of a text.
        string: bool,
    },
    Sequence(Vec<Node>),
    Mapping(Vec<(Node, Node)>),
    Alias,
}

#[derive(Debug, PartialEq)]
pub struct Node {
    pub kind: Kind,
    pub anchor: bool,
}

#[derive(Debug, PartialEq)]
pub enum Invalid {
    /// The text has no document that can be read.
    Document,
    /// Something follows the first document.
    Second,
}

impl Node {
    /// The spelling of a scalar. Every other node has an empty one.
    pub fn text(&self) -> &str {
        match &self.kind {
            Kind::Scalar { text, .. } => text,
            _ => "",
        }
    }
    pub fn null(&self) -> bool {
        matches!(self.kind, Kind::Scalar { null: true, .. })
    }
}

fn scalar(text: String, style: TScalarStyle, tag: Option<Tag>) -> Kind {
    let (null, string) = match tag {
        Some(t) if t.handle == "tag:yaml.org,2002:" || t.handle == "!!" => {
            (t.suffix == "null", t.suffix == "str")
        }
        Some(_) => (false, false),
        None if style == TScalarStyle::Plain => (
            matches!(text.as_str(), "" | "~" | "null" | "Null" | "NULL"),
            !resolves(&text),
        ),
        None => (false, true),
    };
    Kind::Scalar { text, null, string }
}

/// Whether a plain scalar is something else than a text: a null, a boolean, a
/// number, a date or the merge key.
fn resolves(text: &str) -> bool {
    static NUMBER: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^(?:[-+]?(?:\.[0-9]+|[0-9]+(?:\.[0-9]*)?)(?:[eE][-+]?[0-9]+)?|[-+]?0[xX][0-9a-fA-F]+|[-+]?0[oO]?[0-7]+|[-+]?0[bB][01]+)$")
            .expect("a static pattern")
    });
    static DATE: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^[0-9]{4}-[0-9]{1,2}-[0-9]{1,2}(?:(?:[Tt][0-9]{1,2}:[0-9]{1,2}:[0-9]{1,2}(?:\.[0-9]+)?(?:Z|[-+][0-9]{2}:[0-9]{2}))| [0-9]{1,2}:[0-9]{1,2}:[0-9]{1,2}(?:\.[0-9]+)?)?$")
            .expect("a static pattern")
    });
    let word = text.strip_prefix(['+', '-']).unwrap_or(text);
    matches!(
        text,
        "" | "~" | "null" | "Null" | "NULL" | "<<" | ".nan" | ".NaN" | ".NAN"
    ) || matches!(text, "true" | "True" | "TRUE" | "false" | "False" | "FALSE")
        || matches!(word, ".inf" | ".Inf" | ".INF")
        || NUMBER.is_match(&text.replace('_', ""))
        || DATE.is_match(text)
}

struct Reader<'a>(Parser<std::str::Chars<'a>>);

impl Reader<'_> {
    fn next(&mut self) -> Result<Event, Invalid> {
        self.0
            .next_token()
            .map(|(event, _)| event)
            .map_err(|_| Invalid::Document)
    }
    fn node(&mut self, event: Event, depth: usize) -> Result<Node, Invalid> {
        if depth > DEPTH {
            return Err(Invalid::Document);
        }
        let (kind, anchor) = match event {
            Event::Scalar(text, style, anchor, tag) => (scalar(text, style, tag), anchor != 0),
            Event::SequenceStart(anchor, _) => {
                let mut items = Vec::new();
                loop {
                    match self.next()? {
                        Event::SequenceEnd => break,
                        event => items.push(self.node(event, depth + 1)?),
                    }
                }
                (Kind::Sequence(items), anchor != 0)
            }
            Event::MappingStart(anchor, _) => {
                let mut fields = Vec::new();
                loop {
                    let key = match self.next()? {
                        Event::MappingEnd => break,
                        event => self.node(event, depth + 1)?,
                    };
                    let event = self.next()?;
                    fields.push((key, self.node(event, depth + 1)?));
                }
                (Kind::Mapping(fields), anchor != 0)
            }
            Event::Alias(_) => (Kind::Alias, false),
            _ => return Err(Invalid::Document),
        };
        Ok(Node { kind, anchor })
    }
}

/// Whether the directives at the start are those that the reference reads: a
/// tag, or YAML 1.1.
fn readable(text: &str) -> bool {
    text.lines()
        .take_while(|line| matches!(line.trim_start().bytes().next(), None | Some(b'#' | b'%')))
        .filter_map(|line| line.strip_prefix('%'))
        .all(|directive| {
            let (name, rest) = directive.split_once([' ', '\t']).unwrap_or((directive, ""));
            let mut numbers = rest.trim_start().split(['.', ' ', '\t', '#']);
            let version = numbers
                .by_ref()
                .take(2)
                .filter_map(|n| n.parse::<u32>().ok());
            name == "TAG" || name == "YAML" && version.eq([1, 1])
        })
}

pub fn document(text: &str) -> Result<Node, Invalid> {
    let text = text.strip_prefix('\u{feff}').unwrap_or(text);
    if !readable(text) {
        return Err(Invalid::Document);
    }
    let mut reader = Reader(Parser::new_from_str(text));
    let root = loop {
        match reader.next()? {
            Event::StreamStart | Event::DocumentStart => {}
            event => break reader.node(event, 0)?,
        }
    };
    match (reader.next()?, reader.next()) {
        (Event::DocumentEnd, Ok(Event::StreamEnd)) => Ok(root),
        _ => Err(Invalid::Second),
    }
}
