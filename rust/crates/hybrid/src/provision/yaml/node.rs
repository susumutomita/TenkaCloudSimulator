//! The tree of a document, as far as anything here asks for it.
use super::{
    Failed,
    parser::{Event, Parser, Properties},
    resolve::{resolve, short_tag},
    scanner::Style,
};
use std::collections::HashMap;

/// How deep a template can go. Go stops at 10000, which needs a larger stack than a
/// thread of the program has. CloudFormation itself takes far less.
pub(in super::super) const MAX_DEPTH: usize = 500;

#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Kind {
    Document,
    Sequence,
    Mapping,
    Scalar,
    Alias,
}

/// What an alias refers to. It may be a collection that the alias is part of.
#[derive(Clone, Debug, PartialEq)]
pub struct Alias {
    pub value: String,
    pub tag: String,
}

#[derive(Clone, Debug, PartialEq)]
pub struct Node {
    pub kind: Kind,
    pub style: Style,
    /// The text states the tag itself.
    pub tagged: bool,
    pub tag: String,
    pub value: String,
    pub anchor: String,
    pub alias: Option<Alias>,
    /// The keys and values of a mapping follow each other.
    pub content: Vec<Node>,
    /// From 1. It is zero for JSON.
    pub line: isize,
}

impl Node {
    pub fn new(kind: Kind, tag: &str, value: String) -> Self {
        Self {
            kind,
            style: Style::Plain,
            tagged: false,
            tag: tag.into(),
            value,
            anchor: String::new(),
            alias: None,
            content: Vec::new(),
            line: 0,
        }
    }

    pub fn short_tag(&self) -> String {
        let stated = short_tag(&self.tag);
        if !matches!(stated.as_str(), "" | "!") {
            return stated;
        }
        match self.kind {
            Kind::Mapping => "!!map".into(),
            Kind::Sequence => "!!seq".into(),
            Kind::Alias => self
                .alias
                .as_ref()
                .map_or_else(String::new, |to| to.tag.clone()),
            Kind::Scalar if self.style != Style::Plain => "!!str".into(),
            Kind::Scalar => resolve(&self.value).into(),
            Kind::Document => String::new(),
        }
    }
}

fn text(bytes: Vec<u8>) -> String {
    String::from_utf8(bytes)
        .unwrap_or_else(|wrong| String::from_utf8_lossy(wrong.as_bytes()).into_owned())
}

struct Composer<'a> {
    parser: Parser<'a>,
    anchors: HashMap<String, Alias>,
}

/// The only document of a text, or why Go's reader refuses the text.
pub(in super::super) fn document(source: &[u8]) -> Result<Node, String> {
    let mut composer = Composer {
        parser: Parser::new(source),
        anchors: HashMap::new(),
    };
    composer.next()?;
    let (Event::DocumentStart, line) = composer.next()? else {
        return Err("EOF".into());
    };
    let mut root = Node::new(Kind::Document, "", String::new());
    root.line = line + 1;
    let first = composer.next()?;
    root.content.push(composer.node(first, 1)?);
    composer.next()?;
    match composer.parser.next() {
        Ok((Event::StreamEnd, _)) => Ok(root),
        _ => Err("more than one document".into()),
    }
}

impl Composer<'_> {
    fn next(&mut self) -> Result<(Event, isize), String> {
        self.parser
            .next()
            .map_err(|Failed| self.parser.problem().message())
    }

    fn node(&mut self, (event, line): (Event, isize), depth: usize) -> Result<Node, String> {
        if depth > MAX_DEPTH {
            return Err(format!(
                "yaml: line {}: exceeded max depth of {MAX_DEPTH}",
                line + 1
            ));
        }
        let (mut node, is_collection) = match event {
            Event::Alias(name) => {
                let mut node = Node::new(Kind::Alias, "", text(name));
                let Some(target) = self.anchors.get(&node.value) else {
                    return Err(format!("yaml: unknown anchor '{}' referenced", node.value));
                };
                node.alias = Some(target.clone());
                (node, false)
            }
            Event::Scalar(properties, value, style) => {
                let value = text(value);
                let standard = if style != Style::Plain {
                    "!!str"
                } else if value == "<<" {
                    "!!merge"
                } else {
                    resolve(&value)
                };
                let node = Node::new(Kind::Scalar, standard, value);
                (self.with(node, properties, style), false)
            }
            Event::Sequence(properties, style) => {
                let node = Node::new(Kind::Sequence, "!!seq", String::new());
                (self.with(node, properties, style), true)
            }
            Event::Mapping(properties, style) => {
                let node = Node::new(Kind::Mapping, "!!map", String::new());
                (self.with(node, properties, style), true)
            }
            // The parser sends no other event where a value has to be.
            _ => return Err("yaml: unknown problem parsing YAML content".into()),
        };
        node.line = line + 1;
        if !is_collection {
            return Ok(node);
        }
        loop {
            match self.next()? {
                (Event::Close, _) => return Ok(node),
                next => node.content.push(self.node(next, depth + 1)?),
            }
        }
    }

    fn with(&mut self, mut node: Node, properties: Properties, style: Style) -> Node {
        node.style = style;
        let tag = text(properties.tag);
        if !matches!(tag.as_str(), "" | "!") {
            node.tagged = true;
            node.tag = short_tag(&tag);
        }
        node.anchor = text(properties.anchor);
        if !node.anchor.is_empty() {
            let alias = Alias {
                value: node.value.clone(),
                tag: node.short_tag(),
            };
            self.anchors.insert(node.anchor.clone(), alias);
        }
        node
    }
}
