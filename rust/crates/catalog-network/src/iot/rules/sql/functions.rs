//! The functions of AWS IoT SQL that the simulator runs.
use super::{
    eval::Eval,
    json::{Node, Value},
    number,
    parse::NODES,
};
use crate::iot::message::lossy;
use base64::{
    Engine as _,
    alphabet::STANDARD as ALPHABET,
    engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig, STANDARD},
};
use tenka_sim_rules::policy::{lower, upper};

type Call = fn(&mut Eval<'_>, &[Value]) -> Value;

#[derive(Debug)]
pub struct Function {
    name: &'static str,
    pub min: usize,
    pub max: usize,
    /// Not in the SQL version 2015-10-08.
    pub v2016: bool,
    run: Run,
}

#[derive(Debug)]
enum Run {
    Values(Call),
    /// Every argument is converted to a string.
    Texts(fn(&mut Eval<'_>, &[String]) -> Option<Node>),
    /// An Int of a Decimal.
    Rounding(fn(f64) -> f64),
    /// The first argument may be *, the second one is 'base64'.
    Encode,
    Decode,
}

const fn function(name: &'static str, min: usize, max: usize, run: Run) -> Function {
    Function {
        name,
        min,
        max,
        v2016: false,
        run,
    }
}

const fn later(name: &'static str, count: usize, run: Run) -> Function {
    Function {
        v2016: true,
        ..function(name, count, count, run)
    }
}

const FUNCTIONS: &[Function] = &[
    function("abs", 1, 1, Run::Values(abs)),
    function(
        "accountid",
        0,
        0,
        Run::Texts(|eval, _| text(eval.source.account)),
    ),
    function("ceil", 1, 1, Run::Rounding(f64::ceil)),
    function(
        "clientid",
        0,
        0,
        Run::Texts(|eval, _| text(eval.source.client)),
    ),
    function("concat", 1, NODES, Run::Values(concat)),
    later("decode", 2, Run::Decode),
    later("encode", 2, Run::Encode),
    function(
        "endswith",
        2,
        2,
        Run::Texts(|_, s| yes(s[0].ends_with(&s[1]))),
    ),
    function("floor", 1, 1, Run::Rounding(f64::floor)),
    function("get", 2, 2, Run::Values(get)),
    later(
        "isnull",
        1,
        Run::Values(|eval, values| {
            let null = values[0].is_some_and(|id| eval.json[id] == Node::Null);
            Some(eval.json.add(Node::Bool(null)))
        }),
    ),
    later(
        "isundefined",
        1,
        Run::Values(|eval, values| Some(eval.json.add(Node::Bool(values[0].is_none())))),
    ),
    later(
        "length",
        1,
        Run::Texts(|_, s| count(s[0].chars().count() as i128)),
    ),
    function("lower", 1, 1, Run::Texts(|_, s| text(&lower(&s[0])))),
    function(
        "newuuid",
        0,
        0,
        Run::Texts(|eval, _| eval.uuid().map(Node::Text)),
    ),
    function(
        "replace",
        3,
        3,
        Run::Texts(|eval, s| {
            let found = s[0].matches(s[1].as_str()).count();
            eval.room(found.saturating_mul(s[2].len()))
                .then(|| Node::Text(s[0].replace(&s[1], &s[2])))
        }),
    ),
    function("round", 1, 1, Run::Rounding(f64::round)),
    function(
        "startswith",
        2,
        2,
        Run::Texts(|_, s| yes(s[0].starts_with(&s[1]))),
    ),
    function("substring", 2, 3, Run::Values(substring)),
    function(
        "timestamp",
        0,
        0,
        Run::Texts(|eval, _| count(eval.source.now.unix_timestamp_nanos().div_euclid(1_000_000))),
    ),
    function("topic", 0, 1, Run::Values(topic)),
    function("trim", 1, 1, Run::Texts(|_, s| text(s[0].trim()))),
    function("upper", 1, 1, Run::Texts(|_, s| text(&upper(&s[0])))),
];

pub fn find(name: &str) -> Option<&'static Function> {
    FUNCTIONS.iter().find(|function| function.name == name)
}

impl Function {
    pub fn scheme(&self) -> bool {
        matches!(self.run, Run::Encode | Run::Decode)
    }

    /// With `payload` the first argument stands for the bytes of the message.
    pub fn call(&self, eval: &mut Eval<'_>, values: &[Value], payload: bool) -> Value {
        let node = match self.run {
            Run::Values(run) => return run(eval, values),
            Run::Texts(run) => {
                let texts: Option<Vec<_>> = values.iter().map(|value| eval.text(*value)).collect();
                run(eval, &texts?)
            }
            Run::Rounding(round) => {
                let n = eval.number(values[0])?;
                n.whole
                    .map_or_else(|| number::rounded(round(n.decimal)), number::int)
            }
            Run::Encode => {
                let data = if payload {
                    STANDARD.encode(eval.source.payload)
                } else {
                    STANDARD.encode(eval.text(values[0])?)
                };
                Some(Node::Text(data))
            }
            Run::Decode => {
                let data = if payload {
                    decoded(eval.source.payload)
                } else {
                    match values[0].map(|id| &eval.json[id]) {
                        Some(Node::Text(text)) => decoded(text.as_bytes()),
                        _ => Some(Vec::new()),
                    }
                };
                match data {
                    // "The function returns NULL if the string cannot be decoded."
                    None => Some(Node::Null),
                    Some(data) => match eval.json.read(&data) {
                        Some(value) => return Some(value),
                        None => text(&lossy(&data, "\u{fffd}")),
                    },
                }
            }
        };
        node.map(|node| eval.json.add(node))
    }
}

/// Base64 as the reference reads it: without line ends and with whatever the
/// last character holds beyond the last byte.
fn decoded(text: &[u8]) -> Option<Vec<u8>> {
    const LOOSE: GeneralPurpose = GeneralPurpose::new(
        &ALPHABET,
        GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true),
    );
    let text: Vec<u8> = text
        .iter()
        .copied()
        .filter(|b| !b"\r\n".contains(b))
        .collect();
    LOOSE.decode(text).ok()
}

fn text(text: &str) -> Option<Node> {
    Some(Node::Text(text.into()))
}

fn yes(yes: bool) -> Option<Node> {
    Some(Node::Bool(yes))
}

fn count(n: i128) -> Option<Node> {
    Some(Node::Number(n.to_string()))
}

fn abs(eval: &mut Eval<'_>, values: &[Value]) -> Value {
    let n = eval.number(values[0])?;
    let node = match n.whole {
        Some(whole) => number::int(whole.checked_abs()?),
        None => number::decimal(n.decimal.abs()),
    };
    Some(eval.json.add(node?))
}

fn concat(eval: &mut Eval<'_>, values: &[Value]) -> Value {
    if let [value] = values {
        return *value;
    }
    let array = |eval: &Eval<'_>, value: &Value| match value.map(|id| &eval.json[id]) {
        Some(Node::Array(items)) => Some(items.clone()),
        _ => None,
    };
    if !values.iter().any(|value| array(eval, value).is_some()) {
        return eval.join(values);
    }
    let mut out = Vec::new();
    for value in values {
        out.extend(array(eval, value).or_else(|| value.map(|id| vec![id]))?);
    }
    Some(eval.json.add(Node::Array(out)))
}

fn get(eval: &mut Eval<'_>, values: &[Value]) -> Value {
    let index = eval.index(values[1]).and_then(|i| usize::try_from(i).ok());
    let character = match &eval.json[values[0]?] {
        Node::Object(members) => {
            return match values[1].map(|id| &eval.json[id]) {
                Some(Node::Text(name)) => members.get(name),
                _ => members.get(""),
            }
            .copied();
        }
        Node::Array(items) => return items.get(index?).copied(),
        Node::Text(text) => text.chars().nth(index?)?,
        _ => return None,
    };
    Some(eval.json.add(Node::Text(character.into())))
}

fn substring(eval: &mut Eval<'_>, values: &[Value]) -> Value {
    let text = eval.text(values[0])?;
    let length = text.chars().count();
    let mut bounds = [0, length];
    for (bound, value) in bounds.iter_mut().zip(&values[1..]) {
        *bound = usize::try_from(eval.index(*value)?)
            .unwrap_or(0)
            .min(length);
    }
    let [start, end] = bounds;
    let part = text.chars().take(end).skip(start).collect();
    Some(eval.json.add(Node::Text(part)))
}

fn topic(eval: &mut Eval<'_>, values: &[Value]) -> Value {
    let topic = eval.source.topic;
    let part = match values {
        [] => topic,
        values => {
            let level = usize::try_from(eval.index(values[0])?)
                .ok()?
                .checked_sub(1)?;
            topic.split('/').nth(level)?
        }
    };
    Some(eval.json.add(Node::Text(part.into())))
}
