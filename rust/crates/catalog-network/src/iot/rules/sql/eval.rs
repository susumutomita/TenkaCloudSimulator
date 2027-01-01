//! One message while a rule looks at it.
use super::{
    PARAMETER, WORK,
    functions::Function,
    json::{Id, Json, Members, Node, Value},
    number::{self, Number},
    parse::Statement,
};
use crate::iot::message::MAX_PAYLOAD;
use std::cmp::Ordering;
use tenka_sim_aws_catalog::generate::{Entropy, Generator};
use time::OffsetDateTime;

#[derive(Debug)]
pub enum Expression {
    Constant(Node),
    /// The JSON of the payload, or Undefined.
    Document,
    Member(Box<Expression>, String),
    Not(Box<Expression>),
    Binary(Operator, Box<Expression>, Box<Expression>),
    Call(&'static Function, Vec<Expression>),
    /// The bytes of the payload, which may be no text: only the first
    /// argument of encode and decode.
    Payload,
}

#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Operator {
    Or,
    And,
    Equal,
    Unequal,
    Less,
    AtMost,
    Greater,
    AtLeast,
    Add,
    Subtract,
    Multiply,
    Divide,
    Remainder,
}

/// What a message and its surroundings are for the expressions of a rule.
pub struct Source<'a> {
    pub payload: &'a [u8],
    pub topic: &'a str,
    pub client: &'a str,
    pub account: &'a str,
    pub now: OffsetDateTime,
    pub v2016: bool,
}

/// The statement and every template of a rule share this budget: operators and
/// functions charge what they read before they run, so that the time and
/// memory of a message have one limit, however many parts the rule has.
pub struct Eval<'a> {
    pub source: Source<'a>,
    pub json: Json,
    entropy: &'a mut dyn Entropy,
    document: Value,
    used: usize,
    failed: bool,
}

impl Expression {
    pub fn of(&self, eval: &mut Eval<'_>) -> Value {
        match self {
            Self::Constant(node) => Some(eval.json.add(node.clone())),
            Self::Document => eval.document,
            Self::Member(of, name) => {
                let value = of.of(eval);
                eval.json.member(value, name)
            }
            Self::Not(of) => {
                let value = of.of(eval);
                let truth = eval.truth(value)?;
                Some(eval.json.add(Node::Bool(!truth)))
            }
            Self::Binary(operator, left, right) => {
                let (left, right) = (left.of(eval), right.of(eval));
                eval.binary(*operator, left?, right?)
            }
            Self::Call(function, arguments) => {
                let mut values = Vec::new();
                for argument in arguments {
                    let value = argument.of(eval);
                    let fits = match argument {
                        Self::Payload => eval.room(4 + eval.source.payload.len()),
                        _ => eval.charge(value),
                    };
                    if !fits {
                        return None;
                    }
                    values.push(value);
                }
                let payload = matches!(arguments.first(), Some(Self::Payload));
                function.call(eval, &values, payload)
            }
            Self::Payload => None,
        }
    }
}

impl<'a> Eval<'a> {
    pub fn new(source: Source<'a>, entropy: &'a mut dyn Entropy) -> Self {
        let mut json = Json::default();
        let document = json.read(source.payload);
        Self {
            source,
            json,
            entropy,
            document,
            used: 0,
            failed: false,
        }
    }

    /// The result of the statement. None when WHERE is not true.
    pub fn select(&mut self, statement: &Statement) -> Result<Option<Vec<u8>>, String> {
        if let Some(condition) = &statement.condition {
            let value = condition.of(self);
            let truth = self.truth(value);
            self.within()?;
            if truth != Some(true) {
                return Ok(None);
            }
        }
        if statement.star && statement.items.is_empty() {
            return Ok(Some(self.source.payload.to_vec())); // also when it is not JSON
        }
        let selection = match &statement.value {
            Some(value) => value.of(self),
            None => Some(self.list(statement)?),
        };
        self.charge(selection);
        self.within()?;
        let payload = self.json.encode(selection).into_bytes();
        if payload.len() > MAX_PAYLOAD {
            return Err(
                "the result of the SQL statement holds more than 128 KB, the simulator's limit"
                    .into(),
            );
        }
        Ok(Some(payload))
    }

    fn list(&mut self, statement: &Statement) -> Result<Id, String> {
        let mut out = Members::new();
        if statement.star && !self.source.payload.is_empty() {
            let Some(Node::Object(members)) = self.document.map(|id| &self.json[id]) else {
                return Err(
                    "the message is not a JSON object, so nothing can be selected beside *".into(),
                );
            };
            out = members.clone();
        }
        for (path, expression) in &statement.items {
            if let Some(value) = expression.of(self) {
                self.place(&mut out, path, value);
            }
        }
        Ok(self.json.add(Node::Object(out)))
    }

    /// Set the member that a dotted alias names. The objects on the way may
    /// belong to the message, so they are copied.
    fn place(&mut self, out: &mut Members, path: &[String], value: Id) {
        let Some((last, outer)) = path.split_last() else {
            return;
        };
        let mut copies: Vec<Members> = Vec::new();
        for name in outer {
            let holder = copies.last().unwrap_or(out);
            let inner = match holder.get(name).map(|id| &self.json[*id]) {
                Some(Node::Object(members)) => members.clone(),
                _ => Members::new(),
            };
            if !self.room(8 * inner.len()) {
                return;
            }
            copies.push(inner);
        }
        let (mut name, mut value) = (last, value);
        for (outer, mut members) in outer.iter().zip(copies).rev() {
            members.insert(name.clone(), value);
            (name, value) = (outer, self.json.add(Node::Object(members)));
        }
        out.insert(name.clone(), value);
    }

    /// A new identifier. Without one the whole rule fails.
    pub fn uuid(&mut self) -> Option<String> {
        let id = Generator::parse("uuid").and_then(|uuid| uuid.issue("", self.entropy));
        self.failed |= id.is_err();
        id.ok()
    }

    pub fn within(&self) -> Result<(), String> {
        if self.failed {
            return Err("the simulator could not make an identifier".into());
        }
        if self.used <= WORK {
            return Ok(());
        }
        Err(format!(
            "the expressions of the rule read, compare or make more than {WORK} bytes for one message, the simulator's limit"
        ))
    }

    /// Charge bytes that an evaluation is about to use.
    pub fn room(&mut self, bytes: usize) -> bool {
        self.used = self.used.saturating_add(bytes);
        self.used <= WORK
    }

    pub fn charge(&mut self, value: Value) -> bool {
        let size = self.json.size(value, WORK.saturating_sub(self.used));
        self.room(size)
    }

    /// The documented conversion to a string, which Null and Undefined do not
    /// have.
    pub fn text(&mut self, value: Value) -> Option<String> {
        match &self.json[value?] {
            Node::Null => None,
            Node::Text(text) | Node::Number(text) => Some(text.clone()),
            Node::Bool(yes) => Some(yes.to_string()),
            Node::Array(_) | Node::Object(_) => self.charge(value).then(|| self.json.encode(value)),
        }
    }

    fn truth(&self, value: Value) -> Option<bool> {
        match &self.json[value?] {
            Node::Bool(yes) => Some(*yes),
            Node::Text(text) if text.eq_ignore_ascii_case("true") => Some(true),
            // The long s folds to s, as in the reference.
            Node::Text(text) if text.replace('\u{17f}', "s").eq_ignore_ascii_case("false") => {
                Some(false)
            }
            _ => None,
        }
    }

    pub fn number(&self, value: Value) -> Option<Number> {
        number::number(value.map(|id| &self.json[id]), self.source.v2016)
    }

    /// A position as an Int within what a message can hold. As in the
    /// documented examples of substring, the decimal places are cut.
    pub fn index(&self, value: Value) -> Option<i64> {
        let n = self.number(value)?;
        Some(n.decimal.trunc().clamp(-1., MAX_PAYLOAD as f64) as i64)
    }

    fn binary(&mut self, operator: Operator, left: Id, right: Id) -> Value {
        use Operator::*;
        let (l, r) = (Some(left), Some(right));
        if !self.charge(l) || !self.charge(r) {
            return None;
        }
        let node = match operator {
            And | Or => {
                let (a, b) = (self.truth(l)?, self.truth(r)?);
                Node::Bool(if operator == And { a && b } else { a || b })
            }
            Equal | Unequal => {
                let v2016 = self.source.v2016;
                let same = |a: &str, b: &str| number::same(a, b, v2016);
                Node::Bool(self.json.equal(left, right, same) == (operator == Equal))
            }
            Less | AtMost | Greater | AtLeast => {
                let (a, b) = (self.number(l)?, self.number(r)?);
                let order = match (a.whole, b.whole) {
                    (Some(a), Some(b)) => a.cmp(&b),
                    _ => a.decimal.partial_cmp(&b.decimal)?,
                };
                Node::Bool(match operator {
                    Less => order == Ordering::Less,
                    AtMost => order != Ordering::Greater,
                    Greater => order == Ordering::Greater,
                    _ => order != Ordering::Less,
                })
            }
            Add if [left, right]
                .iter()
                .any(|id| matches!(self.json[*id], Node::Text(_))) =>
            {
                return self.join(&[l, r]);
            }
            _ => arithmetic(operator, self.number(l)?, self.number(r)?)?,
        };
        Some(self.json.add(node))
    }

    pub fn join(&mut self, values: &[Value]) -> Value {
        let parts: Option<String> = values.iter().map(|value| self.text(*value)).collect();
        Some(self.json.add(Node::Text(parts?)))
    }
}

fn arithmetic(operator: Operator, a: Number, b: Number) -> Option<Node> {
    use Operator::*;
    if matches!(operator, Divide | Remainder) && b.decimal == 0. {
        return None;
    }
    if let (Some(a), Some(b)) = (a.whole, b.whole) {
        return number::int(match operator {
            Add => a.checked_add(b),
            Subtract => a.checked_sub(b),
            Multiply => a.checked_mul(b),
            Divide => a.checked_div(b),
            _ => a.checked_rem(b),
        }?);
    }
    let (a, b) = (a.decimal, b.decimal);
    number::decimal(match operator {
        Add => a + b,
        Subtract => a - b,
        Multiply => a * b,
        Divide => a / b,
        _ => a % b,
    })
}

/// A text with its templates replaced holds no more than a target can take.
pub fn bounded(text: &str) -> Result<(), String> {
    if text.len() <= PARAMETER {
        return Ok(());
    }
    Err(format!(
        "an action parameter with its templates replaced holds at most {PARAMETER} bytes, the simulator's limit"
    ))
}
