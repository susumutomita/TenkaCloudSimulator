//! Reads one SELECT statement of the documented subset of GoogleSQL.
use super::value::{Cell, Kind, day, instant};
use crate::front::{Fault, Result, fault};
use crate::text::{clip, quote, same_name};
use regex::Regex;
use std::sync::LazyLock;

// Bounds of a statement, checked while it is read.
const STATEMENT: usize = 16 << 10;
/// Parentheses, NOT and unary minus around one expression.
const NESTING: usize = 32;
pub const TABLES: usize = 4;
/// Columns of a result.
pub const OUTPUT: usize = 100;
/// Items of GROUP BY and of ORDER BY.
const KEYS: usize = 10;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Op {
    Literal,
    Name,
    Star,
    // The analysis replaces names by these.
    Column,
    Item,
    Key,
    Aggregate,
    Float,
    And,
    Or,
    Not,
    IsNull,
    IsTrue,
    IsFalse,
    Equal,
    Unequal,
    Less,
    AtMost,
    Greater,
    AtLeast,
    Between,
    In,
    Like,
    Add,
    Subtract,
    Multiply,
    Divide,
    Negate,
    CountAll,
    Count,
    Sum,
    Average,
    Least,
    Most,
}

impl Op {
    /// The name in a message.
    pub fn name(self) -> &'static str {
        match self {
            Self::Literal => "literal",
            Self::Name => "name",
            Self::Star => "star",
            Self::Column => "column",
            Self::Item => "item",
            Self::Key => "key",
            Self::Aggregate => "aggregate",
            Self::Float => "float",
            Self::And => "AND",
            Self::Or => "OR",
            Self::Not => "NOT",
            Self::IsNull => "IS NULL",
            Self::IsTrue => "IS TRUE",
            Self::IsFalse => "IS FALSE",
            Self::Equal => "=",
            Self::Unequal => "!=",
            Self::Less => "<",
            Self::AtMost => "<=",
            Self::Greater => ">",
            Self::AtLeast => ">=",
            Self::Between => "BETWEEN",
            Self::In => "IN",
            Self::Like => "LIKE",
            Self::Add => "+",
            Self::Subtract => "-",
            Self::Multiply => "*",
            Self::Divide => "/",
            Self::Negate => "negate",
            Self::CountAll => "COUNT(*)",
            Self::Count => "COUNT",
            Self::Sum => "SUM",
            Self::Average => "AVG",
            Self::Least => "MIN",
            Self::Most => "MAX",
        }
    }
    pub fn is_aggregate(self) -> bool {
        matches!(
            self,
            Self::CountAll | Self::Count | Self::Sum | Self::Average | Self::Least | Self::Most
        )
    }
}

/// An expression. The analysis replaces names by columns and fills in the type.
#[derive(Clone, Debug)]
pub struct Node {
    pub op: Op,
    pub at: usize,
    pub args: Vec<Node>,
    /// Of a name.
    pub path: Vec<String>,
    /// Of a literal.
    pub value: Cell,
    /// Of an aggregate function.
    pub distinct: bool,
    pub kind: Kind,
    /// The table of a column.
    pub slot: usize,
    /// Of a column, group key, aggregate or SELECT item.
    pub index: usize,
}

impl Node {
    pub fn new(op: Op, at: usize, args: Vec<Node>) -> Self {
        Self {
            op,
            at,
            args,
            path: Vec::new(),
            value: Cell::Null,
            distinct: false,
            kind: Kind::Null,
            slot: 0,
            index: 0,
        }
    }
    fn literal(at: usize, value: Cell) -> Self {
        let mut node = Self::new(Op::Literal, at, Vec::new());
        node.value = value;
        node
    }
    /// Turns a string literal into a DATE or TIMESTAMP literal.
    pub fn coerce(&mut self, to: Kind) -> bool {
        let Some(value) = convert(&self.value, to) else {
            return false;
        };
        self.kind = to;
        self.value = value;
        true
    }
}

/// A text as a DATE or TIMESTAMP.
pub fn convert(value: &Cell, to: Kind) -> Option<Cell> {
    match (value, to) {
        (Cell::Text(text), Kind::Date) => day(text).map(Cell::Date),
        (Cell::Text(text), Kind::Timestamp) => instant(text).map(Cell::Timestamp),
        _ => None,
    }
}

pub struct Select {
    pub expr: Node,
    pub alias: String,
}

pub struct Order {
    pub expr: Node,
    pub descending: bool,
    pub nulls_first: bool,
}

pub struct Source {
    pub path: Vec<String>,
    pub alias: String,
    pub at: usize,
    /// LEFT JOIN.
    pub outer: bool,
    /// None for the first table.
    pub on: Option<Node>,
}

#[derive(Default)]
pub struct Statement {
    pub items: Vec<Select>,
    pub from: Vec<Source>,
    pub filter: Option<Node>,
    pub having: Option<Node>,
    pub group: Vec<Node>,
    pub order: Vec<Order>,
    pub limit: Option<i64>,
    pub offset: i64,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Shape {
    End,
    Name,
    /// `name`
    Quoted,
    Text,
    Number,
    Symbol,
}

#[derive(Clone)]
struct Token {
    shape: Shape,
    /// Upper case for a reserved word.
    text: String,
    reserved: bool,
    at: usize,
}

impl Token {
    fn describe(&self) -> String {
        match self.shape {
            Shape::End => "end of statement".into(),
            Shape::Text => "string literal".into(),
            Shape::Number => format!("number {}", clip(&self.text)),
            _ => quote(&clip(&self.text)),
        }
    }
}

const RESERVED: &str = "ALL AND ANY ARRAY AS ASC ASSERT_ROWS_MODIFIED AT BETWEEN BY CASE CAST COLLATE CONTAINS CREATE CROSS CUBE \
    CURRENT DEFAULT DEFINE DESC DISTINCT ELSE END ENUM ESCAPE EXCEPT EXCLUDE EXISTS EXTRACT FALSE FETCH FOLLOWING FOR FROM FULL GRAPH_TABLE \
    GROUP GROUPING GROUPS HASH HAVING IF IGNORE IN INNER INTERSECT INTERVAL INTO IS JOIN LATERAL LEFT LIKE LIMIT LOOKUP MERGE NATURAL NEW NO \
    NOT NULL NULLS OF ON OR ORDER OUTER OVER PARTITION PRECEDING PROTO QUALIFY RANGE RECURSIVE RESPECT RIGHT ROLLUP ROWS SELECT SET SOME \
    STRUCT TABLESAMPLE THEN TO TREAT TRUE UNBOUNDED UNION UNNEST USING WHEN WHERE WINDOW WITH WITHIN";

/// A refusal of the statement at a position of its text.
pub fn refuse(text: &str, at: usize, message: impl std::fmt::Display) -> Fault {
    let before = &text[..at.min(text.len())];
    let line = before.matches('\n').count() + 1;
    let column = before
        .rsplit('\n')
        .next()
        .unwrap_or_default()
        .chars()
        .count()
        + 1;
    invalid_query(format!("{message} at [{line}:{column}]"))
}

pub fn invalid_query(message: impl Into<String>) -> Fault {
    fault(400, "invalidQuery", message)
}

fn is_letter(c: u8) -> bool {
    c == b'_' || c.is_ascii_alphabetic()
}

/// Reads one token ahead.
struct Parser<'a> {
    text: &'a str,
    /// The offset after the token.
    next: usize,
    token: Token,
    depth: usize,
}

/// Reads one SELECT statement.
pub fn parse(text: &str) -> Result<Statement> {
    if text.len() > STATEMENT {
        return Err(invalid_query(
            "The query is longer than 16 KiB, the limit of the simulator.",
        ));
    }
    let mut parser = Parser {
        text,
        next: 0,
        token: Token {
            shape: Shape::End,
            text: String::new(),
            reserved: false,
            at: 0,
        },
        depth: 0,
    };
    parser.advance()?;
    let statement = parser.statement()?;
    if parser.token.shape != Shape::End {
        return Err(parser.unexpected());
    }
    Ok(statement)
}

impl Parser<'_> {
    fn fail(&self, at: usize, message: impl std::fmt::Display) -> Fault {
        refuse(self.text, at, message)
    }

    /// Refuses the current token. The parser does not know whether GoogleSQL
    /// would accept it.
    fn unexpected(&self) -> Fault {
        let token = self.token.describe();
        self.fail(self.token.at, format!("Unexpected {token}: the statement is not valid GoogleSQL or is outside the SELECT subset of the simulator"))
    }

    /// The offset of the next token, after white space and comments.
    fn gap(&self) -> Result<usize> {
        let mut at = self.next;
        loop {
            let rest = &self.text[at..];
            match rest.as_bytes() {
                [b' ' | b'\t' | b'\r' | b'\n' | b'\x0c' | b'\x0b', ..] => at += 1,
                [b'#', ..] | [b'-', b'-', ..] => {
                    at += rest.find('\n').map_or(rest.len(), |end| end + 1);
                }
                [b'/', b'*', ..] => {
                    let end = rest[2..].find("*/");
                    at += end.ok_or_else(|| self.fail(at, "Unclosed comment"))? + 4;
                }
                _ => return Ok(at),
            }
        }
    }

    /// Reads the next token.
    fn advance(&mut self) -> Result<()> {
        static NUMBER: LazyLock<Regex> = LazyLock::new(|| {
            Regex::new(r"^(0[xX][0-9a-fA-F]+|([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?)")
                .expect("fixed pattern")
        });
        let at = self.gap()?;
        let rest = &self.text[at..];
        let bytes = rest.as_bytes();
        let word = |c: &u8| is_letter(*c) || c.is_ascii_digit();
        let mut token = Token {
            shape: Shape::Symbol,
            text: String::new(),
            reserved: false,
            at,
        };
        let length = match bytes {
            [] => {
                token.shape = Shape::End;
                0
            }
            [b'\'' | b'"' | b'`', ..] => return self.quoted(at),
            [first, ..] if is_letter(*first) => {
                token.shape = Shape::Name;
                bytes.iter().take_while(|c| word(c)).count()
            }
            [b'0'..=b'9', ..] | [b'.', b'0'..=b'9', ..] => {
                token.shape = Shape::Number;
                let length = NUMBER.find(rest).map_or(1, |m| m.len());
                if bytes.get(length).is_some_and(word) {
                    return Err(self.fail(at, "A number must be separated from the name after it"));
                }
                length
            }
            [b'<', b'=' | b'>', ..] | [b'>' | b'!', b'=', ..] => 2,
            [first, ..] if b"().,*+-/=<>;".contains(first) => 1,
            _ => {
                token.text = rest.chars().take(1).collect();
                self.token = token;
                return Err(self.unexpected());
            }
        };
        token.text = rest[..length].into();
        if token.shape == Shape::Name {
            let upper = token.text.to_ascii_uppercase();
            if RESERVED.split(' ').any(|word| word == upper) {
                token.text = upper;
                token.reserved = true;
            }
        }
        self.token = token;
        self.next = at + length;
        Ok(())
    }

    /// Reads a string literal or a quoted name, which use the same escapes.
    fn quoted(&mut self, at: usize) -> Result<()> {
        let bytes = self.text.as_bytes();
        let quote = bytes[at];
        if quote != b'`' && bytes[at..].starts_with(&[quote; 3]) {
            return Err(self.fail(
                at,
                "Triple-quoted strings are not supported by the simulator",
            ));
        }
        let mut out = Vec::new();
        let mut i = at + 1;
        while let Some(&c) = bytes.get(i).filter(|c| !matches!(c, b'\n' | b'\r')) {
            i += 1;
            if c == quote {
                let text = String::from_utf8(out).unwrap_or_default();
                if quote == b'`' && text.is_empty() {
                    return Err(self.fail(at, "Invalid empty identifier"));
                }
                self.next = i;
                self.token = Token {
                    shape: if quote == b'`' {
                        Shape::Quoted
                    } else {
                        Shape::Text
                    },
                    text,
                    reserved: false,
                    at,
                };
                return Ok(());
            }
            let Some(&escaped) = bytes.get(i).filter(|_| c == b'\\') else {
                out.push(c);
                continue;
            };
            let (digits, base, start) = match escaped {
                b'a' => (0, 0x07, i),
                b'b' => (0, 0x08, i),
                b'f' => (0, 0x0c, i),
                b'n' => (0, b'\n'.into(), i),
                b'r' => (0, b'\r'.into(), i),
                b't' => (0, b'\t'.into(), i),
                b'v' => (0, 0x0b, i),
                b'\\' | b'?' | b'"' | b'\'' | b'`' => (0, escaped.into(), i),
                b'x' | b'X' => (2, 16, i + 1),
                b'u' => (4, 16, i + 1),
                b'U' => (8, 16, i + 1),
                _ => (3, 8, i),
            };
            if digits == 0 {
                out.push(base as u8);
                i += 1;
                continue;
            }
            let code = bytes
                .get(start..start + digits)
                .and_then(|digits| std::str::from_utf8(digits).ok())
                .filter(|digits| digits.chars().all(|d| d.is_digit(base)))
                .and_then(|digits| u32::from_str_radix(digits, base).ok())
                .and_then(char::from_u32)
                .ok_or_else(|| self.fail(i - 1, "Illegal escape sequence"))?;
            out.extend_from_slice(code.encode_utf8(&mut [0; 4]).as_bytes());
            i = start + digits;
        }
        Err(self.fail(at, "Unclosed string or identifier literal"))
    }

    fn sees(&self, text: &str) -> bool {
        self.token.text == text && (self.token.reserved || self.token.shape == Shape::Symbol)
    }
    /// Reads the token if it is the reserved word or symbol.
    fn take(&mut self, text: &str) -> Result<bool> {
        let found = self.sees(text);
        if found {
            self.advance()?;
        }
        Ok(found)
    }
    fn expect(&mut self, text: &str) -> Result<()> {
        if self.take(text)? {
            Ok(())
        } else {
            Err(self.unexpected())
        }
    }
    fn is_name(&self) -> bool {
        self.token.shape == Shape::Quoted || self.token.shape == Shape::Name && !self.token.reserved
    }
    /// A name as the caller wrote it: after a dot, a reserved word is a name
    /// as well.
    fn spelling(&self) -> String {
        if self.token.reserved {
            self.text[self.token.at..self.next].into()
        } else {
            self.token.text.clone()
        }
    }
    /// Reads an optional alias.
    fn alias(&mut self) -> Result<String> {
        let explicit = self.take("AS")?;
        if self.is_name() {
            let name = self.token.text.clone();
            self.advance()?;
            return Ok(name);
        }
        if explicit {
            return Err(self.unexpected());
        }
        Ok(String::new())
    }

    fn statement(&mut self) -> Result<Statement> {
        let mut s = Statement::default();
        if !self.take("SELECT")? {
            let token = self.token.describe();
            return Err(self.fail(
                self.token.at,
                format!(
                    "The simulator runs only one SELECT statement, which cannot begin with {token}"
                ),
            ));
        }
        loop {
            if s.items.len() == OUTPUT {
                return Err(self.fail(
                    self.token.at,
                    format!("The simulator accepts at most {OUTPUT} SELECT items"),
                ));
            }
            let at = self.token.at;
            let (expr, alias) = if self.take("*")? {
                (Node::new(Op::Star, at, Vec::new()), String::new())
            } else {
                let expr = self.expression()?;
                let named = expr.op != Op::Star;
                (expr, if named { self.alias()? } else { String::new() })
            };
            s.items.push(Select { expr, alias });
            // A trailing comma is valid.
            if !self.take(",")? || self.token.reserved && self.token.text == "FROM" {
                break;
            }
        }
        if self.take("FROM")? {
            self.sources(&mut s)?;
        }
        if !s.from.is_empty() && self.take("ORDER")? {
            self.expect("BY")?;
            self.order(&mut s)?;
        }
        if self.take("LIMIT")? {
            s.limit = Some(self.count()?);
            if self.is_name() && same_name(&self.token.text, "OFFSET") {
                self.advance()?;
                s.offset = self.count()?;
            }
        }
        self.take(";")?;
        Ok(s)
    }

    /// Everything from the first table to HAVING.
    fn sources(&mut self, s: &mut Statement) -> Result<()> {
        s.from.push(self.table()?);
        loop {
            let outer = self.take("LEFT")?;
            if outer {
                self.take("OUTER")?;
            } else if !self.take("INNER")? && self.token.text != "JOIN" {
                break;
            }
            self.expect("JOIN")?;
            if s.from.len() == TABLES {
                return Err(self.fail(
                    self.token.at,
                    format!("The simulator joins at most {TABLES} tables"),
                ));
            }
            let mut joined = self.table()?;
            joined.outer = outer;
            self.expect("ON")?;
            joined.on = Some(self.expression()?);
            s.from.push(joined);
        }
        if self.take("WHERE")? {
            s.filter = Some(self.expression()?);
        }
        if self.take("GROUP")? {
            self.expect("BY")?;
            loop {
                if s.group.len() == KEYS {
                    return Err(self.fail(
                        self.token.at,
                        format!("The simulator accepts at most {KEYS} GROUP BY items"),
                    ));
                }
                s.group.push(self.expression()?);
                if !self.take(",")? {
                    break;
                }
            }
        }
        if self.take("HAVING")? {
            s.having = Some(self.expression()?);
        }
        Ok(())
    }

    fn order(&mut self, s: &mut Statement) -> Result<()> {
        loop {
            if s.order.len() == KEYS {
                return Err(self.fail(
                    self.token.at,
                    format!("The simulator accepts at most {KEYS} ORDER BY items"),
                ));
            }
            let expr = self.expression()?;
            let descending = self.take("DESC")?;
            if !descending {
                self.take("ASC")?;
            }
            let mut nulls_first = !descending;
            if self.take("NULLS")? {
                nulls_first = same_name(&self.token.text, "FIRST");
                if !self.is_name() || !nulls_first && !same_name(&self.token.text, "LAST") {
                    return Err(self.unexpected());
                }
                self.advance()?;
            }
            s.order.push(Order {
                expr,
                descending,
                nulls_first,
            });
            if !self.take(",")? {
                return Ok(());
            }
        }
    }

    fn count(&mut self) -> Result<i64> {
        let n = self.token.text.parse().ok();
        let n = n.filter(|_| self.token.shape == Shape::Number);
        let n = n.ok_or_else(|| self.unexpected())?;
        self.advance()?;
        Ok(n)
    }

    fn table(&mut self) -> Result<Source> {
        // A project ID may have hyphens in the first part of a path without quotes.
        static HYPHENATED: LazyLock<Regex> = LazyLock::new(|| {
            Regex::new("^[A-Za-z_][A-Za-z0-9_]*(-[A-Za-z0-9_]+)+").expect("fixed pattern")
        });
        let at = self.token.at;
        if self.is_name()
            && self.token.shape == Shape::Name
            && let Some(whole) = HYPHENATED.find(&self.text[at..])
        {
            self.token.text = whole.as_str().into();
            self.next = at + whole.len();
        }
        let mut path: Vec<String> = Vec::new();
        loop {
            if !self.is_name() && (path.is_empty() || !self.token.reserved) {
                return Err(self.unexpected());
            }
            if self.token.shape == Shape::Quoted {
                path.extend(self.token.text.split('.').map(str::to_owned));
            } else {
                path.push(self.spelling());
            }
            self.advance()?;
            if !self.take(".")? {
                break;
            }
        }
        if path.len() > 3 {
            return Err(self.fail(at, "A table is named project.dataset.table, dataset.table or, with a default dataset, table"));
        }
        if path
            .iter()
            .any(|part| same_name(part, "INFORMATION_SCHEMA") || part.contains('*'))
        {
            return Err(self.fail(
                at,
                "INFORMATION_SCHEMA views and wildcard tables are not supported by the simulator",
            ));
        }
        let mut alias = self.alias()?;
        if alias.is_empty() {
            alias = path.last().cloned().unwrap_or_default();
        }
        Ok(Source {
            path,
            alias,
            at,
            outer: false,
            on: None,
        })
    }

    fn expression(&mut self) -> Result<Node> {
        self.chain("OR", Op::Or, |p| p.chain("AND", Op::And, Self::negation))
    }

    fn chain(
        &mut self,
        word: &str,
        op: Op,
        operand: impl Fn(&mut Self) -> Result<Node>,
    ) -> Result<Node> {
        let first = operand(self)?;
        if !self.token.reserved || self.token.text != word {
            return Ok(first);
        }
        let mut node = Node::new(op, self.token.at, vec![first]);
        while self.take(word)? {
            node.args.push(operand(self)?);
        }
        Ok(node)
    }

    /// Bounds the recursion of the parser and of everything that later walks
    /// the expression.
    fn nested(&mut self, operand: impl Fn(&mut Self) -> Result<Node>) -> Result<Node> {
        if self.depth == NESTING {
            return Err(self.fail(
                self.token.at,
                format!("The simulator accepts expressions nested at most {NESTING} deep"),
            ));
        }
        self.depth += 1;
        let node = operand(self)?;
        self.depth -= 1;
        Ok(node)
    }

    fn negation(&mut self) -> Result<Node> {
        let at = self.token.at;
        if !self.take("NOT")? {
            return self.comparison();
        }
        Ok(Node::new(Op::Not, at, vec![self.nested(Self::negation)?]))
    }

    /// Reads one comparison: they do not associate, as in GoogleSQL.
    fn comparison(&mut self) -> Result<Node> {
        let left = self.sum()?;
        let at = self.token.at;
        for (symbol, op) in [
            ("=", Op::Equal),
            ("!=", Op::Unequal),
            ("<>", Op::Unequal),
            ("<=", Op::AtMost),
            (">=", Op::AtLeast),
            ("<", Op::Less),
            (">", Op::Greater),
        ] {
            if self.take(symbol)? {
                let right = self.sum()?;
                return Ok(Node::new(op, at, vec![left, right]));
            }
        }
        let negated = |node: Node, not| {
            if not {
                Node::new(Op::Not, at, vec![node])
            } else {
                node
            }
        };
        if self.take("IS")? {
            let not = self.take("NOT")?;
            for (word, op) in [
                ("NULL", Op::IsNull),
                ("TRUE", Op::IsTrue),
                ("FALSE", Op::IsFalse),
            ] {
                if self.take(word)? {
                    return Ok(negated(Node::new(op, at, vec![left]), not));
                }
            }
            return Err(self.unexpected());
        }
        let not = self.take("NOT")?;
        let mut args = vec![left];
        let op = if self.take("BETWEEN")? {
            args.push(self.sum()?);
            self.expect("AND")?;
            args.push(self.sum()?);
            Op::Between
        } else if self.take("LIKE")? {
            args.push(self.sum()?);
            Op::Like
        } else if self.take("IN")? {
            self.expect("(")?;
            loop {
                args.push(self.nested(Self::expression)?);
                if !self.take(",")? {
                    break;
                }
            }
            self.expect(")")?;
            Op::In
        } else if not {
            return Err(self.unexpected());
        } else {
            return Ok(args.remove(0));
        };
        Ok(negated(Node::new(op, at, args), not))
    }

    fn sum(&mut self) -> Result<Node> {
        self.binary([("+", Op::Add), ("-", Op::Subtract)], |p| {
            p.binary([("*", Op::Multiply), ("/", Op::Divide)], Self::unary)
        })
    }

    fn binary(
        &mut self,
        symbols: [(&str, Op); 2],
        operand: impl Fn(&mut Self) -> Result<Node>,
    ) -> Result<Node> {
        let mut left = operand(self)?;
        loop {
            let at = self.token.at;
            let found = symbols.iter().find(|(symbol, _)| self.sees(symbol));
            let Some((_, op)) = found.filter(|_| left.op != Op::Star) else {
                return Ok(left);
            };
            self.advance()?;
            let right = operand(self)?;
            left = Node::new(*op, at, vec![left, right]);
        }
    }

    fn unary(&mut self) -> Result<Node> {
        let at = self.token.at;
        if !self.take("-")? {
            return self.primary();
        }
        if self.token.shape == Shape::Number {
            return self.numeral("-", at);
        }
        Ok(Node::new(Op::Negate, at, vec![self.nested(Self::unary)?]))
    }

    fn numeral(&mut self, sign: &str, at: usize) -> Result<Node> {
        let text = format!("{sign}{}", self.token.text);
        let hexadecimal = text.to_ascii_lowercase().split_once("0x").map(|(_, hex)| {
            let magnitude = u64::from_str_radix(hex, 16).ok().map(i128::from)?;
            i64::try_from(if sign.is_empty() {
                magnitude
            } else {
                -magnitude
            })
            .ok()
        });
        let value = match hexadecimal {
            Some(whole) => whole.map(Cell::Int),
            None => text.parse().ok().map(Cell::Int).or_else(|| {
                let float: Option<f64> = text.parse().ok();
                float
                    .filter(|f| text.contains(['.', 'e', 'E']) && f.is_finite())
                    .map(Cell::Float)
            }),
        };
        let value = value
            .ok_or_else(|| self.fail(at, format!("Invalid number literal: {}", clip(&text))))?;
        self.advance()?;
        Ok(Node::literal(at, value))
    }

    fn primary(&mut self) -> Result<Node> {
        let at = self.token.at;
        if self.token.shape == Shape::Number {
            return self.numeral("", at);
        }
        if self.token.shape == Shape::Text {
            let value = Cell::Text(self.token.text.as_str().into());
            self.advance()?;
            return Ok(Node::literal(at, value));
        }
        for (word, value) in [
            ("NULL", Cell::Null),
            ("TRUE", Cell::Bool(true)),
            ("FALSE", Cell::Bool(false)),
        ] {
            if self.take(word)? {
                return Ok(Node::literal(at, value));
            }
        }
        if self.take("(")? {
            let node = self.nested(Self::expression)?;
            if node.op == Op::Star {
                return Err(self.unexpected());
            }
            self.expect(")")?;
            return Ok(node);
        }
        if self.is_name() {
            return self.name();
        }
        Err(self.unexpected())
    }

    /// Reads a column, table.*, a DATE or TIMESTAMP literal or a call.
    fn name(&mut self) -> Result<Node> {
        let first = self.token.clone();
        let mut node = Node::new(Op::Name, first.at, Vec::new());
        node.path.push(first.text.clone());
        self.advance()?;
        let upper = first.text.to_uppercase();
        let to = match upper.as_str() {
            "DATE" => Kind::Date,
            "TIMESTAMP" => Kind::Timestamp,
            _ => Kind::Null,
        };
        if first.shape == Shape::Name && self.token.shape == Shape::Text && to != Kind::Null {
            let mut literal = Node::literal(first.at, Cell::Text(self.token.text.as_str().into()));
            if !literal.coerce(to) {
                return Err(self.fail(first.at, format!("Invalid {upper} literal")));
            }
            self.advance()?;
            return Ok(literal);
        }
        while self.take(".")? {
            if self.take("*")? {
                node.op = Op::Star;
                return Ok(node);
            }
            if !matches!(self.token.shape, Shape::Name | Shape::Quoted) {
                return Err(self.unexpected());
            }
            node.path.push(self.spelling());
            self.advance()?;
        }
        if self.token.text != "(" || self.token.shape != Shape::Symbol {
            return Ok(node);
        }
        let op = [Op::Count, Op::Sum, Op::Average, Op::Least, Op::Most]
            .into_iter()
            .find(|op| op.name() == upper)
            .filter(|_| node.path.len() == 1 && first.shape == Shape::Name);
        let Some(op) = op else {
            let name = clip(&node.path.join("."));
            return Err(self.fail(
                first.at,
                format!("Function not supported by the simulator: {name}"),
            ));
        };
        self.advance()?;
        if op == Op::Count && self.take("*")? {
            node.op = Op::CountAll;
        } else {
            node.op = op;
            node.distinct = !matches!(op, Op::Least | Op::Most) && self.take("DISTINCT")?;
            node.args = vec![self.nested(Self::expression)?];
        }
        self.expect(")")?;
        Ok(node)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// The answers are those of the Go version, with ~ for the common part. An
    /// empty one means that the statement is read.
    #[test]
    fn a_statement_is_read_or_refused_at_its_place() {
        let outside = ": the statement is not valid GoogleSQL or is outside the SELECT subset of the simulator";
        for (statement, answer) in [
            ("SELECT 1", ""),
            ("SELECT", "Unexpected end of statement~ at [1:7]"),
            ("SELECT 1 +", "Unexpected end of statement~ at [1:11]"),
            ("SELECT 1 FROM", "Unexpected end of statement~ at [1:14]"),
            ("SELECT (1", "Unexpected end of statement~ at [1:10]"),
            (
                "SELECT 'a",
                "Unclosed string or identifier literal at [1:8]",
            ),
            (
                "SELECT `a",
                "Unclosed string or identifier literal at [1:8]",
            ),
            (
                "SELECT 1e",
                "A number must be separated from the name after it at [1:8]",
            ),
            (
                "SELECT 0x",
                "A number must be separated from the name after it at [1:8]",
            ),
            ("SELECT DATE '2026-02-30'", "Invalid DATE literal at [1:8]"),
            (
                "SELECT TIMESTAMP '2026-01-01T00:00:00+25:00'",
                "Invalid TIMESTAMP literal at [1:8]",
            ),
            ("SELECT 1 ORDER", r#"Unexpected "ORDER"~ at [1:10]"#),
            ("SELECT 1 LIMIT x", r#"Unexpected "x"~ at [1:16]"#),
            ("SELECT 1 LIMIT -1", r#"Unexpected "-"~ at [1:16]"#),
            ("SELECT 1;", ""),
            ("SELECT 1; SELECT 2", r#"Unexpected "SELECT"~ at [1:11]"#),
            (
                "DELETE FROM a.b",
                r#"The simulator runs only one SELECT statement, which cannot begin with "DELETE" at [1:1]"#,
            ),
            ("SELECT CAST(1 AS FOO)", r#"Unexpected "CAST"~ at [1:8]"#),
            (
                "SELECT FOO(1)",
                "Function not supported by the simulator: FOO at [1:8]",
            ),
            ("SELECT COUNT(*) OVER ()", r#"Unexpected "OVER"~ at [1:17]"#),
            (
                "SELECT a FROM b JOIN c USING (x)",
                r#"Unexpected "USING"~ at [1:24]"#,
            ),
            ("SELECT 1 /* x", "Unclosed comment at [1:10]"),
            (
                "SELECT 1 -- x
, 2",
                "",
            ),
            (
                "SELECT * EXCEPT (a) FROM t.x",
                r#"Unexpected "EXCEPT"~ at [1:10]"#,
            ),
            (
                "SELECT 99999999999999999999",
                "Invalid number literal: 99999999999999999999 at [1:8]",
            ),
            (r#"SELECT '\q'"#, "Illegal escape sequence at [1:9]"),
            (
                r#"SELECT r'\q', """a
b""""#,
                "Illegal escape sequence at [1:10]",
            ),
            (
                "WITH a AS (SELECT 1) SELECT * FROM a",
                r#"The simulator runs only one SELECT statement, which cannot begin with "WITH" at [1:1]"#,
            ),
            (
                "SELECT 1 UNION ALL SELECT 2",
                r#"Unexpected "UNION"~ at [1:10]"#,
            ),
            (
                "SELECT CASE WHEN TRUE THEN 1 END",
                r#"Unexpected "CASE"~ at [1:8]"#,
            ),
            ("SELECT CASE END", r#"Unexpected "CASE"~ at [1:8]"#),
            ("SELECT x IS 1", "Unexpected number 1~ at [1:13]"),
            (
                "SELECT 1 BETWEEN 2",
                "Unexpected end of statement~ at [1:19]",
            ),
            ("SELECT 1 IN ()", r#"Unexpected ")"~ at [1:14]"#),
            ("SELECT @p", r#"Unexpected "@"~ at [1:8]"#),
            ("SELECT 1 AS", "Unexpected end of statement~ at [1:12]"),
            ("SELECT 1 a b", r#"Unexpected "b"~ at [1:12]"#),
            (
                "SELECT ROW(1)",
                "Function not supported by the simulator: ROW at [1:8]",
            ),
            (
                "SELECT EXISTS(SELECT 1)",
                r#"Unexpected "EXISTS"~ at [1:8]"#,
            ),
            ("SELECT [1,2]", r#"Unexpected "["~ at [1:8]"#),
            (
                "SELECT SAFE_DIVIDE(1)",
                "Function not supported by the simulator: SAFE_DIVIDE at [1:8]",
            ),
            ("SELECT 1 WHERE TRUE", r#"Unexpected "WHERE"~ at [1:10]"#),
            ("SELECT é", r#"Unexpected "é"~ at [1:8]"#),
            (
                "SELECT SUM(1) FROM t.x HAVING",
                "Unexpected end of statement~ at [1:30]",
            ),
            (
                "-- x",
                "The simulator runs only one SELECT statement, which cannot begin with end of statement at [1:5]",
            ),
            (
                "SELECT INTERVAL 1 DAY",
                r#"Unexpected "INTERVAL"~ at [1:8]"#,
            ),
            ("SELECT NOT", "Unexpected end of statement~ at [1:11]"),
            ("SELECT 1 <> 2 != 3", r#"Unexpected "!="~ at [1:15]"#),
            ("SELECT 1 == 2", r#"Unexpected "="~ at [1:11]"#),
            ("SELECT $", r#"Unexpected "$"~ at [1:8]"#),
        ] {
            let found = match parse(statement) {
                Ok(_) => String::new(),
                Err(Fault::Refused(refusal)) => refusal.message.replace(outside, "~"),
                Err(Fault::Internal(error)) => error,
            };
            assert_eq!(found, answer, "{statement}");
        }
        let deep = format!("SELECT {}1{}", "(".repeat(200), ")".repeat(200));
        let Err(Fault::Refused(refusal)) = parse(&deep) else {
            panic!("a statement of 200 levels is read");
        };
        assert!(refusal.message.ends_with("at most 32 deep at [1:41]"));
    }
}
