//! Preserve scalar spelling, tags and duplicate keys until the template
//! checks run. Aliases are never expanded.
use tenka_sim_rules::cfn::{self, Object, Result, Value};
use yaml_rust2::{
    parser::{Event, Parser, Tag},
    scanner::{Marker, TScalarStyle},
};

const INVALID: &str = "Invalid YAML/JSON template.";
const BOUND: &str = "template exceeds local depth/node bound";

struct Document<'a> {
    body: &'a str,
    events: std::iter::Peekable<std::vec::IntoIter<(Event, Marker)>>,
    nodes: usize,
}

pub(super) fn parse(body: &str) -> Result<Object> {
    if body.is_empty() || body.len() > cfn::STRING_BYTES {
        return Err("Use a TemplateBody of 1–51200 bytes.".into());
    }
    let mut parser = Parser::new_from_str(body);
    let mut events = Vec::new();
    loop {
        let pair = parser.next_token().map_err(|_| INVALID)?;
        if pair.0 == Event::StreamEnd {
            break;
        }
        events.push(pair);
    }
    if !matches!(
        events.as_slice(),
        [
            (Event::StreamStart, _),
            (Event::DocumentStart, _),
            ..,
            (Event::DocumentEnd, _)
        ]
    ) || events
        .iter()
        .filter(|(e, _)| *e == Event::DocumentStart)
        .count()
        != 1
    {
        return Err(INVALID.into());
    }
    let mut events = events.into_iter().peekable();
    events.next();
    events.next();
    let mut doc = Document {
        body,
        events,
        nodes: 1,
    };
    let root = doc.value(1)?;
    Ok(match root {
        Value::Object(map) => map,
        _ => Object::new(),
    })
}

fn tag(tag: Option<Tag>) -> String {
    tag.map(|t| {
        if t.handle == "tag:yaml.org,2002:" {
            format!("!!{}", t.suffix)
        } else {
            t.handle + &t.suffix
        }
    })
    .unwrap_or_default()
}

fn scalar(s: String, style: TScalarStyle, tag: &str) -> Value {
    let plain = style == TScalarStyle::Plain && tag.is_empty();
    if tag == "!!null" || plain && matches!(s.as_str(), "" | "~" | "null" | "Null" | "NULL") {
        Value::Null
    } else if tag == "!!bool"
        || plain
            && matches!(
                s.as_str(),
                "true" | "True" | "TRUE" | "false" | "False" | "FALSE"
            )
    {
        Value::Bool(s.eq_ignore_ascii_case("true"))
    } else {
        Value::String(s)
    }
}

impl Document<'_> {
    fn charge(&mut self, depth: usize) -> Result<()> {
        if depth > cfn::DEPTH || self.nodes >= cfn::NODES {
            return Err(BOUND.into());
        }
        self.nodes += 1;
        Ok(())
    }
    fn end(&mut self, event: Event) -> bool {
        self.events.next_if(|(e, _)| *e == event).is_some()
    }
    // Go uses the YAML key node's raw Value without interpreting tags
    // or resolving aliases. Collection keys therefore have the empty key.
    fn mapping_key(&mut self) -> Result<String> {
        let (key, pos) = self.events.next().ok_or(INVALID)?;
        match key {
            Event::Scalar(k, ..) => Ok(k),
            Event::MappingStart(..) | Event::SequenceStart(..) => {
                let mut level = 1;
                while level != 0 {
                    match self.events.next().ok_or(INVALID)?.0 {
                        Event::MappingStart(..) | Event::SequenceStart(..) => level += 1,
                        Event::MappingEnd | Event::SequenceEnd => level -= 1,
                        _ => {}
                    }
                }
                Ok(String::new())
            }
            Event::Alias(_) => {
                use yaml_rust2::scanner::{Scanner, Token, TokenType};
                Scanner::new(self.body.chars())
                    .find_map(|token| match token {
                        Token(m, TokenType::Alias(k)) if m.index() == pos.index() => Some(k),
                        _ => None,
                    })
                    .ok_or_else(|| INVALID.into())
            }
            _ => Err(INVALID.into()),
        }
    }
    fn value(&mut self, mut depth: usize) -> Result<Value> {
        self.charge(depth)?;
        let (e, pos) = self.events.next().ok_or(INVALID)?;
        let name = tag(match &e {
            Event::MappingStart(_, t) | Event::SequenceStart(_, t) | Event::Scalar(_, _, _, t) => {
                t.clone()
            }
            _ => return Err("unsupported YAML node".into()),
        });
        let key = match name.as_str() {
            "!Equals" | "!Not" | "!And" | "!If" | "!Select" | "!Join" | "!Split" => {
                if !matches!(e, Event::SequenceStart(..)) {
                    return Err("intrinsic shorthand requires a sequence".into());
                }
                Some(format!("Fn::{}", &name[1..]))
            }
            "!Base64" | "!GetAZs" => {
                match &e {
                    Event::Scalar(v, TScalarStyle::Plain, ..) if v.is_empty() => {
                        return Err("Base64/GetAZs requires an explicit operand".into());
                    }
                    Event::Scalar(..) | Event::MappingStart(..) => {}
                    _ => return Err("Base64/GetAZs shorthand requires a scalar or mapping".into()),
                }
                depth += 1;
                self.charge(depth)?;
                Some(format!("Fn::{}", &name[1..]))
            }
            n if n.starts_with('!') && !n.starts_with("!!") => {
                if !matches!(e, Event::Scalar(..)) {
                    // Collection events point at the opening delimiter. Go
                    // reports the tag itself. Rescan only on this error path.
                    use yaml_rust2::scanner::{Scanner, Token, TokenType};
                    let pos = Scanner::new(self.body.chars())
                        .take_while(|t| t.0.index() <= pos.index())
                        .filter_map(|t| match t {
                            Token(m, TokenType::Tag(h, s)) if h == "!" && s == n[1..] => Some(m),
                            _ => None,
                        })
                        .last()
                        .unwrap_or(pos);
                    return Err(format!(
                        "intrinsic shorthand must be scalar at line {}, column {}",
                        pos.line(),
                        pos.col() + 1
                    ));
                }
                Some(match n {
                    "!Condition" | "!Ref" => n[1..].to_owned(),
                    "!Sub" | "!GetAtt" => format!("Fn::{}", &n[1..]),
                    _ => return Err(format!("unsupported intrinsic tag {n}")),
                })
            }
            _ => None,
        };
        let value = match e {
            Event::Scalar(v, style, ..) => scalar(v, style, &name),
            Event::MappingStart(..) => {
                let mut map = Object::new();
                while !self.end(Event::MappingEnd) {
                    let k = self.mapping_key()?;
                    if map.contains_key(&k) {
                        return Err(format!("duplicate template key {k}"));
                    }
                    map.insert(k, self.value(depth + 1)?);
                }
                Value::Object(map)
            }
            Event::SequenceStart(..) => {
                let mut list = Vec::new();
                while !self.end(Event::SequenceEnd) {
                    list.push(self.value(depth + 1)?)
                }
                Value::Array(list)
            }
            _ => return Err(INVALID.into()),
        };
        Ok(match key {
            Some(k) => Value::Object([(k, value)].into()),
            None => value,
        })
    }
}
