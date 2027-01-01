//! The JSON that one message and its rule work with, as nodes of one list: a
//! copy of a value is its number, and no depth of nesting needs recursion.
use serde_json::value::RawValue;
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::raw;

/// The nesting that the JSON decoder of the reference accepts.
const DEPTH: usize = 10_000;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Id(usize);

/// What does not exist is Undefined, here None, which JSON cannot hold.
pub type Value = Option<Id>;
pub type Members = BTreeMap<String, Id>;

#[derive(Clone, Debug, PartialEq)]
pub enum Node {
    Null,
    Bool(bool),
    /// As it was written.
    Number(String),
    Text(String),
    Array(Vec<Id>),
    Object(Members),
}

#[derive(Debug, Default)]
pub struct Json(Vec<Node>);

impl std::ops::Index<Id> for Json {
    type Output = Node;
    fn index(&self, id: Id) -> &Node {
        &self.0[id.0]
    }
}

enum Open {
    Array(Vec<Id>),
    Object(Members, Option<String>),
}

enum Part<'a> {
    Value(Id),
    Key(&'a str),
    Sign(char),
}

impl Json {
    pub fn add(&mut self, node: Node) -> Id {
        self.0.push(node);
        Id(self.0.len() - 1)
    }

    /// The one JSON value of these bytes, or Undefined for anything else.
    pub fn read(&mut self, data: &[u8]) -> Value {
        let data = raw::normalize(data);
        let text = serde_json::from_slice::<&RawValue>(&data).ok()?.get();
        let start = self.0.len();
        let value = self.parse(text);
        if value.is_none() {
            self.0.truncate(start);
        }
        value
    }

    /// Valid JSON, which has one way to go on at every byte.
    fn parse(&mut self, text: &str) -> Value {
        let mut open = Vec::new();
        let mut rest = text.trim_start_matches([' ', '\t', '\r', '\n', ',', ':']);
        loop {
            let first = rest.bytes().next()?;
            let length = match first {
                b'"' => quoted(rest)?,
                b'[' | b'{' | b']' | b'}' => 1,
                _ => rest
                    .find([',', ']', '}', ' ', '\t', '\r', '\n'])
                    .unwrap_or(rest.len()),
            };
            let (token, after) = rest.split_at(length);
            rest = after.trim_start_matches([' ', '\t', '\r', '\n', ',', ':']);
            let node = match first {
                b'[' | b'{' => {
                    if open.len() == DEPTH {
                        return None;
                    }
                    open.push(match first {
                        b'[' => Open::Array(Vec::new()),
                        _ => Open::Object(Members::new(), None),
                    });
                    continue;
                }
                b']' | b'}' => match open.pop()? {
                    Open::Array(items) => Node::Array(items),
                    Open::Object(members, _) => Node::Object(members),
                },
                b'"' => {
                    let text = serde_json::from_str::<String>(token).ok()?;
                    if let Some(Open::Object(_, key @ None)) = open.last_mut() {
                        *key = Some(text);
                        continue;
                    }
                    Node::Text(text)
                }
                b'n' => Node::Null,
                b't' | b'f' => Node::Bool(first == b't'),
                _ => Node::Number(token.into()),
            };
            let id = self.add(node);
            match open.last_mut() {
                None => return Some(id),
                Some(Open::Array(items)) => items.push(id),
                Some(Open::Object(members, key)) => {
                    members.insert(key.take()?, id);
                }
            }
        }
    }

    /// The JSON of a value; Undefined alone is an empty text (documented).
    pub fn encode(&self, value: Value) -> String {
        let mut out = String::new();
        let mut left: Vec<Part> = value.map(Part::Value).into_iter().collect();
        while let Some(part) = left.pop() {
            match part {
                Part::Sign(sign) => out.push(sign),
                Part::Key(key) => {
                    escape(&mut out, key);
                    out.push(':');
                }
                Part::Value(id) => match &self[id] {
                    Node::Null => out.push_str("null"),
                    Node::Bool(yes) => out.push_str(if *yes { "true" } else { "false" }),
                    Node::Number(text) => out.push_str(text),
                    Node::Text(text) => escape(&mut out, text),
                    Node::Array(items) => {
                        out.push('[');
                        left.push(Part::Sign(']'));
                        for (i, item) in items.iter().enumerate().rev() {
                            left.push(Part::Value(*item));
                            left.extend((i > 0).then_some(Part::Sign(',')));
                        }
                    }
                    Node::Object(members) => {
                        out.push('{');
                        left.push(Part::Sign('}'));
                        for (i, (key, member)) in members.iter().enumerate().rev() {
                            left.extend([Part::Value(*member), Part::Key(key)]);
                            left.extend((i > 0).then_some(Part::Sign(',')));
                        }
                    }
                },
            }
        }
        out
    }

    /// About the size of the JSON of a value. It stops above the limit, since
    /// a value can hold the same large part many times.
    pub fn size(&self, value: Value, limit: usize) -> usize {
        let mut size = 0;
        let mut left = vec![value];
        while let Some(next) = left.pop() {
            size += 4;
            match next.map(|id| &self[id]) {
                Some(Node::Text(text) | Node::Number(text)) => size += text.len(),
                Some(Node::Array(items)) => left.extend(items.iter().copied().map(Some)),
                Some(Node::Object(members)) => {
                    size += members.keys().map(String::len).sum::<usize>();
                    left.extend(members.values().copied().map(Some));
                }
                _ => {}
            }
            if size > limit {
                break;
            }
        }
        size
    }

    pub fn member(&self, value: Value, name: &str) -> Value {
        match value.map(|id| &self[id]) {
            Some(Node::Object(members)) => members.get(name).copied(),
            _ => None,
        }
    }

    /// Values of different types are not equal; `same` compares two numbers.
    pub fn equal(&self, left: Id, right: Id, same: impl Fn(&str, &str) -> bool) -> bool {
        let mut pairs = vec![(left, right)];
        while let Some((left, right)) = pairs.pop() {
            match (&self[left], &self[right]) {
                (Node::Number(a), Node::Number(b)) if same(a, b) => {}
                (Node::Array(a), Node::Array(b)) if a.len() == b.len() => {
                    pairs.extend(a.iter().copied().zip(b.iter().copied()));
                }
                (Node::Object(a), Node::Object(b)) if a.len() == b.len() => {
                    for (name, member) in a {
                        let Some(other) = b.get(name) else {
                            return false;
                        };
                        pairs.push((*member, *other));
                    }
                }
                (Node::Null, Node::Null) => {}
                (Node::Bool(a), Node::Bool(b)) if a == b => {}
                (Node::Text(a), Node::Text(b)) if a == b => {}
                _ => return false,
            }
        }
        true
    }
}

/// The length of the string that the text begins with.
fn quoted(text: &str) -> Option<usize> {
    let mut bytes = text.bytes().enumerate().skip(1);
    while let Some((i, byte)) = bytes.next() {
        match byte {
            b'\\' => drop(bytes.next()),
            b'"' => return Some(i + 1),
            _ => {}
        }
    }
    None
}

/// As the encoder of the reference, which also escapes two line separators.
fn escape(out: &mut String, text: &str) {
    let plain = serde_json::Value::from(text).to_string();
    out.push_str(
        &plain
            .replace('\u{2028}', "\\u2028")
            .replace('\u{2029}', "\\u2029"),
    );
}
