//! The parser of statements and templates. It reads one token ahead, and its
//! first error ends the input.
use super::{
    SOURCE, V2016,
    eval::{Expression, Operator},
    functions::{self, Function},
    json::Node,
};
use crate::iot::message;
use std::sync::LazyLock;
use tenka_sim_rules::policy::quoted_key as quoted;

// Choices of the simulator.
/// Values and operators in one statement or template.
pub const NODES: usize = 256;
/// Nested parentheses, calls and prefix operators.
const DEPTH: usize = 32;

const RESERVED: &[&str] = &[
    "SELECT", "FROM", "WHERE", "AS", "AND", "OR", "NOT", "IN", "EXISTS", "CASE", "WHEN", "THEN",
    "ELSE", "END", "TRUE", "FALSE", "NULL",
];

#[derive(Debug, Default)]
pub struct Statement {
    /// The topic filter of FROM, empty without one.
    pub filter: String,
    /// SELECT *, alone or before items.
    pub star: bool,
    pub value: Option<Expression>,
    pub items: Vec<(Vec<String>, Expression)>,
    pub condition: Option<Expression>,
}

#[derive(Clone, Copy, Debug, PartialEq)]
enum Kind {
    End,
    Number,
    Text,
    Name,
    Sign,
}

#[derive(Clone)]
pub struct Parser<'a> {
    source: &'a str,
    at: usize,
    kind: Kind,
    text: &'a str,
    v2016: bool,
    nodes: usize,
    depth: usize,
    failed: Option<String>,
}

/// How tightly an operator binds.
fn power(word: &str) -> Option<(Operator, u8)> {
    Some(match word {
        "OR" => (Operator::Or, 1),
        "AND" => (Operator::And, 2),
        "=" => (Operator::Equal, 4),
        "<>" => (Operator::Unequal, 4),
        "<" => (Operator::Less, 4),
        "<=" => (Operator::AtMost, 4),
        ">" => (Operator::Greater, 4),
        ">=" => (Operator::AtLeast, 4),
        "+" => (Operator::Add, 5),
        "-" => (Operator::Subtract, 5),
        "*" => (Operator::Multiply, 6),
        "/" => (Operator::Divide, 6),
        "%" => (Operator::Remainder, 6),
        _ => return None,
    })
}

impl Statement {
    pub fn parse(sql: &str, version: &str) -> Result<Self, String> {
        if sql.len() > SOURCE {
            return Err(format!(
                "The simulator supports SQL statements of at most {SOURCE} bytes of UTF-8."
            ));
        }
        Parser::new(sql, version == V2016).statement()
    }
}

impl<'a> Parser<'a> {
    pub fn new(source: &'a str, v2016: bool) -> Self {
        let mut parser = Self {
            source,
            at: 0,
            kind: Kind::End,
            text: "",
            v2016,
            nodes: 0,
            depth: 0,
            failed: None,
        };
        parser.advance();
        parser
    }

    fn fail(&mut self, message: impl Into<String>) {
        self.failed.get_or_insert_with(|| message.into());
        (self.kind, self.text) = (Kind::End, "");
    }

    fn advance(&mut self) {
        static TOKEN: LazyLock<regex::Regex> = LazyLock::new(|| {
            regex::Regex::new(
                r#"^(?:((?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?)|('[^']*'|"[^"]*")|([A-Za-z_][A-Za-z0-9_]*)|(<=|>=|<>|[-+*/%=<>(),.}]))"#,
            )
            .expect("constant pattern")
        });
        let rest = self.source[self.at..].trim_start_matches([' ', '\t', '\r', '\n']);
        self.at = self.source.len() - rest.len();
        (self.kind, self.text) = (Kind::End, "");
        if self.failed.is_some() || rest.is_empty() {
            return;
        }
        let Some(found) = TOKEN.captures(rest) else {
            let start: String = rest.chars().take(20).collect();
            self.fail(format!(
                "The simulator does not support the SQL at byte {}: {}.",
                self.at,
                quoted(&start)
            ));
            return;
        };
        let kinds = [Kind::Number, Kind::Text, Kind::Name, Kind::Sign];
        for (i, kind) in kinds.into_iter().enumerate() {
            if let Some(token) = found.get(i + 1) {
                (self.kind, self.text) = (kind, token.as_str());
                self.at += token.len();
            }
        }
    }

    /// The sign or upper-case keyword ahead.
    fn word(&self) -> String {
        match self.kind {
            Kind::Sign | Kind::Name => self.text.to_ascii_uppercase(),
            _ => String::new(),
        }
    }

    fn take(&mut self, word: &str) -> bool {
        if self.word() != word {
            return false;
        }
        self.advance();
        self.failed.is_none()
    }

    fn expect(&mut self, word: &str) {
        if !self.take(word) {
            self.fail(format!("{word} is expected before {}.", quoted(self.text)));
        }
    }

    fn name(&mut self) -> String {
        let name = self.text;
        if self.kind != Kind::Name {
            self.fail(format!("A name is expected before {}.", quoted(name)));
        }
        self.advance();
        name.to_owned()
    }

    fn end<T>(self, parsed: T) -> Result<T, String> {
        match self.failed {
            Some(message) => Err(message),
            None => Ok(parsed),
        }
    }

    fn statement(mut self) -> Result<Statement, String> {
        let mut out = Statement::default();
        self.expect("SELECT");
        let ahead = self.clone();
        if self.take("VALUE") && self.starts_value() {
            out.value = Some(self.expression(1));
        } else {
            self = ahead; // value is an attribute here
            self.list(&mut out);
        }
        if self.take("FROM") {
            if self.kind != Kind::Text {
                self.fail("FROM needs one topic filter in quotes.");
            } else {
                out.filter = self.text[1..self.text.len() - 1].to_owned();
                if let Err(refusal) = message::filter(&out.filter) {
                    self.fail(format!("FROM: {}", refusal.fault.message));
                }
            }
            self.advance();
        }
        if self.take("WHERE") {
            out.condition = Some(self.expression(1));
        }
        if self.kind != Kind::End {
            self.fail(format!(
                "The simulator does not support the SQL statement at {}.",
                quoted(self.text)
            ));
        }
        self.end(out)
    }

    /// One expression up to its closing brace, and the text after that.
    pub fn template(mut self) -> Result<(Expression, &'a str), String> {
        let expression = self.expression(1);
        if self.word() != "}" {
            self.fail(format!(
                "A substitution template is ${{expression}}; the simulator does not support {}.",
                quoted(self.text)
            ));
        }
        let after = &self.source[self.at..];
        self.end((expression, after))
    }

    fn list(&mut self, out: &mut Statement) {
        let mut first = true;
        while first || self.take(",") {
            let star = self.take("*");
            let (expression, mut path) = if star {
                (Expression::Document, None)
            } else {
                self.operand(1)
            };
            if self.take("AS") {
                let mut alias = vec![self.name()];
                while self.take(".") {
                    alias.push(self.name());
                }
                path = Some(alias);
            }
            match path {
                Some(path) => out.items.push((path, expression)),
                None if star && first => out.star = true,
                None => self.fail("The simulator needs AS and a name for every selected expression that is not an attribute."),
            }
            first = false;
        }
    }

    fn starts_value(&self) -> bool {
        match self.kind {
            Kind::Number | Kind::Text => true,
            Kind::Name => !RESERVED[..6].contains(&self.word().as_str()),
            _ => self.text == "(",
        }
    }

    fn expression(&mut self, least: u8) -> Expression {
        self.operand(least).0
    }

    /// An expression whose operators bind at least this tightly. An attribute
    /// also has the name that it gets in the result: its last part.
    fn operand(&mut self, least: u8) -> (Expression, Option<Vec<String>>) {
        self.depth += 1;
        if self.depth > DEPTH {
            self.fail(format!(
                "The simulator supports {DEPTH} nested expressions."
            ));
        }
        let (mut left, mut attribute) = if self.take("NOT") {
            (Expression::Not(self.expression(3).into()), None)
        } else if self.take("-") {
            let zero = Expression::Constant(Node::Number("0".into()));
            let value = self.expression(7);
            let negative = Expression::Binary(Operator::Subtract, zero.into(), value.into());
            (negative, None)
        } else {
            self.primary()
        };
        while let Some((operator, power)) = power(&self.word()).filter(|(_, power)| *power >= least)
        {
            self.advance();
            let right = self.expression(power + 1);
            left = Expression::Binary(operator, left.into(), right.into());
            attribute = None;
            self.count();
        }
        self.depth -= 1;
        (left, attribute)
    }

    fn count(&mut self) {
        self.nodes += 1;
        if self.nodes > NODES {
            self.fail(format!(
                "The simulator supports {NODES} values and operators in an expression."
            ));
        }
    }

    fn primary(&mut self) -> (Expression, Option<Vec<String>>) {
        self.count();
        let (kind, text, word) = (self.kind, self.text, self.word());
        let constant = match (kind, word.as_str()) {
            (Kind::Number, _) => Some(Node::Number(text.into())),
            (Kind::Text, _) => Some(Node::Text(text[1..text.len() - 1].into())),
            (_, "TRUE" | "FALSE") => Some(Node::Bool(word == "TRUE")),
            (_, "NULL") => Some(Node::Null),
            _ => None,
        };
        if let Some(value) = constant {
            self.advance();
            return (Expression::Constant(value), None);
        }
        let (mut expression, mut attribute) = if self.take("(") {
            let inner = self.expression(1);
            self.expect(")");
            (inner, None)
        } else if kind == Kind::Name && !RESERVED.contains(&word.as_str()) {
            self.advance();
            if self.take("(") {
                (self.call(text), None)
            } else {
                let member = Expression::Member(Expression::Document.into(), text.into());
                (member, Some(vec![text.to_owned()]))
            }
        } else {
            self.fail(format!(
                "The simulator does not support the SQL at {}.",
                quoted(text)
            ));
            return (Expression::Constant(Node::Null), None);
        };
        while self.take(".") {
            let name = self.name();
            if attribute.is_some() {
                attribute = Some(vec![name.clone()]);
            }
            expression = Expression::Member(expression.into(), name);
            self.count();
        }
        (expression, attribute)
    }

    /// The arguments of a function. A wrong number of them is refused here;
    /// AWS makes the result Undefined.
    fn call(&mut self, name: &str) -> Expression {
        let function = functions::find(&name.to_ascii_lowercase());
        match function {
            None => self.fail(format!(
                "The simulator does not support the SQL function {name}."
            )),
            Some(function) if function.v2016 && !self.v2016 => self.fail(format!(
                "The function {name} needs awsIotSqlVersion {V2016}."
            )),
            _ => {}
        }
        let (min, max) = function.map_or((0, 0), |f: &Function| (f.min, f.max));
        let scheme = function.is_some_and(Function::scheme);
        let mut arguments = Vec::new();
        while !self.take(")") {
            if self.kind == Kind::End {
                self.fail(format!("The arguments of {name} have no end."));
                break;
            }
            if !arguments.is_empty() {
                self.expect(",");
            }
            if scheme && arguments.is_empty() && self.take("*") {
                arguments.push(Expression::Payload);
                continue;
            }
            if scheme && arguments.len() == 1 && !matches!(self.text, "'base64'" | "\"base64\"") {
                self.fail(format!(
                    "The simulator supports only 'base64' as the encoding scheme of {name}."
                ));
            }
            arguments.push(self.expression(1));
        }
        if !(min..=max).contains(&arguments.len()) {
            self.fail(format!("The function {name} has {min} to {max} arguments."));
        }
        match function {
            Some(function) => Expression::Call(function, arguments),
            None => Expression::Constant(Node::Null),
        }
    }
}
