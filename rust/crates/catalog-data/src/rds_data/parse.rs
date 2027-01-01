//! The small SQL grammar that the local Aurora clusters understand. It is
//! neither MySQL nor PostgreSQL, and no text of it ever reaches SQLite.
use super::{MAX_TEXT, sql_error};
use serde::{Deserialize, Serialize};
use tenka_sim_aws_catalog::{handover::quote, value::Failure};

type Result<T> = std::result::Result<T, Failure>;

const MAX_IDENTIFIER: usize = 63;
const KEYWORDS: &[&str] = &[
    "and", "asc", "bigint", "bool", "boolean", "by", "create", "delete", "desc", "drop", "exists",
    "false", "from", "if", "insert", "int", "integer", "into", "is", "key", "limit", "not", "null",
    "or", "order", "primary", "select", "set", "table", "text", "true", "update", "values",
    "varchar", "where",
];

#[derive(Debug, Clone, PartialEq)]
pub enum Value {
    Null,
    Integer(i64),
    Text(String),
    Bool(bool),
}

#[derive(Debug, Clone, PartialEq)]
pub enum Expr {
    Parameter(String),
    Value(Value),
}

/// The stored form of a column. The order of the members is part of it.
#[derive(Debug, Clone, PartialEq, Deserialize, Serialize)]
pub struct Column {
    pub name: String,
    #[serde(rename = "type")]
    pub kind: String,
    #[serde(default, skip_serializing_if = "is_zero")]
    pub size: usize,
    #[serde(default, rename = "notNull", skip_serializing_if = "is_false")]
    pub not_null: bool,
    #[serde(default, skip_serializing_if = "is_false")]
    pub primary: bool,
}
fn is_zero(n: &usize) -> bool {
    *n == 0
}
fn is_false(b: &bool) -> bool {
    !*b
}

#[derive(Debug, Clone, Copy, PartialEq)]
pub enum Comparison {
    Equal,
    Different,
    Less,
    AtMost,
    Greater,
    AtLeast,
}
impl Comparison {
    fn parse(text: &str) -> Option<Self> {
        Some(match text {
            "=" => Self::Equal,
            "<>" | "!=" => Self::Different,
            "<" => Self::Less,
            "<=" => Self::AtMost,
            ">" => Self::Greater,
            ">=" => Self::AtLeast,
            _ => return None,
        })
    }
    pub fn symbol(self) -> &'static str {
        match self {
            Self::Equal => "=",
            Self::Different => "<>",
            Self::Less => "<",
            Self::AtMost => "<=",
            Self::Greater => ">",
            Self::AtLeast => ">=",
        }
    }
    pub fn holds(self, order: std::cmp::Ordering) -> bool {
        match self {
            Self::Equal => order.is_eq(),
            Self::Different => order.is_ne(),
            Self::Less => order.is_lt(),
            Self::AtMost => order.is_le(),
            Self::Greater => order.is_gt(),
            Self::AtLeast => order.is_ge(),
        }
    }
}

#[derive(Debug, PartialEq)]
pub enum Test {
    IsNull,
    IsNotNull,
    Compare(Comparison, Expr),
}

#[derive(Debug, PartialEq)]
pub struct Predicate {
    pub column: String,
    pub test: Test,
}

#[derive(Debug, PartialEq)]
pub enum Statement {
    Create {
        table: String,
        columns: Vec<Column>,
    },
    Drop {
        table: String,
        if_exists: bool,
    },
    Insert {
        table: String,
        /// None when the statement names no columns.
        columns: Option<Vec<String>>,
        rows: Vec<Vec<Expr>>,
    },
    Select {
        table: String,
        /// None for every column.
        columns: Option<Vec<String>>,
        filter: Vec<Predicate>,
        /// Each column and whether it is descending.
        order: Vec<(String, bool)>,
        limit: Option<i64>,
    },
    Update {
        table: String,
        sets: Vec<(String, Expr)>,
        filter: Vec<Predicate>,
    },
    Delete {
        table: String,
        filter: Vec<Predicate>,
    },
}

#[derive(Debug, PartialEq)]
enum Token {
    Word(String),
    Number(String),
    Text(String),
    Parameter(String),
    Symbol(&'static str),
    End,
}

fn run(text: &str, accept: fn(u8) -> bool) -> &str {
    let end = text.bytes().position(|b| !accept(b)).unwrap_or(text.len());
    &text[..end]
}
fn in_word(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b == b'_'
}

/// The text of a quoted string and how long it is with its quotes. A doubled
/// quote stands for one.
fn quoted(text: &str) -> Result<(String, usize)> {
    let mut value = String::new();
    let mut at = 1;
    loop {
        let Some(end) = text[at..].find('\'') else {
            return Err(sql_error("unterminated quoted string"));
        };
        value.push_str(&text[at..at + end]);
        at += end + 1;
        if !text[at..].starts_with('\'') {
            return Ok((value, at));
        }
        value.push('\'');
        at += 1;
    }
}

fn tokens(text: &str) -> Result<Vec<Token>> {
    const SYMBOLS: &[&str] = &[
        "<=", ">=", "!=", "<>", "<", ">", "(", ")", ",", ";", "*", "=", "-",
    ];
    let near = |what: &str| sql_error(format!("syntax error at or near {}", quote(what)));
    let mut out = Vec::new();
    let mut rest = text;
    while let Some(c) = rest.chars().next() {
        let length = match c {
            ' ' | '\t' | '\n' | '\r' => 1,
            'a'..='z' | 'A'..='Z' | '_' => {
                let word = run(rest, in_word);
                out.push(Token::Word(word.into()));
                word.len()
            }
            '0'..='9' => {
                let digits = run(rest, |b| b.is_ascii_digit());
                out.push(Token::Number(digits.into()));
                digits.len()
            }
            '\'' => {
                let (value, length) = quoted(rest)?;
                out.push(Token::Text(value));
                length
            }
            ':' => {
                let name = run(&rest[1..], in_word);
                if name.is_empty() {
                    return Err(near(":"));
                }
                out.push(Token::Parameter(name.into()));
                name.len() + 1
            }
            _ => {
                let symbol = SYMBOLS
                    .iter()
                    .find(|symbol| rest.starts_with(**symbol))
                    .ok_or_else(|| near(c.encode_utf8(&mut [0; 4])))?;
                out.push(Token::Symbol(symbol));
                symbol.len()
            }
        };
        rest = &rest[length..];
    }
    out.push(Token::End);
    Ok(out)
}

struct Parser {
    tokens: Vec<Token>,
    at: usize,
}

impl Parser {
    fn peek(&self) -> &Token {
        self.tokens.get(self.at).unwrap_or(&Token::End)
    }
    fn skip(&mut self) {
        self.at += 1;
    }
    fn fail(&self) -> Failure {
        let near = match self.peek() {
            Token::End => return sql_error("syntax error at end of input"),
            Token::Text(text) => format!("'{text}'"),
            Token::Word(text) | Token::Number(text) | Token::Parameter(text) => quote(text),
            Token::Symbol(text) => quote(text),
        };
        sql_error(format!("syntax error at or near {near}"))
    }
    fn keyword(&mut self, word: &str) -> bool {
        let found = matches!(self.peek(), Token::Word(text) if text.eq_ignore_ascii_case(word));
        self.at += usize::from(found);
        found
    }
    fn expect(&mut self, word: &str) -> Result<()> {
        self.keyword(word).then_some(()).ok_or_else(|| self.fail())
    }
    fn symbol(&mut self, symbol: &str) -> bool {
        let found = matches!(self.peek(), Token::Symbol(text) if *text == symbol);
        self.at += usize::from(found);
        found
    }
    fn expect_symbol(&mut self, symbol: &str) -> Result<()> {
        self.symbol(symbol).then_some(()).ok_or_else(|| self.fail())
    }
    /// One or more items with a comma between them.
    fn list<T>(&mut self, item: fn(&mut Self) -> Result<T>) -> Result<Vec<T>> {
        let mut items = vec![item(self)?];
        while self.symbol(",") {
            items.push(item(self)?);
        }
        Ok(items)
    }

    fn identifier(&mut self) -> Result<String> {
        let Token::Word(text) = self.peek() else {
            return Err(self.fail());
        };
        let name = text.to_ascii_lowercase();
        if KEYWORDS.contains(&name.as_str()) {
            return Err(self.fail());
        }
        if name.len() > MAX_IDENTIFIER {
            return Err(sql_error(format!(
                "identifier {text} is longer than {MAX_IDENTIFIER} characters"
            )));
        }
        self.skip();
        Ok(name)
    }

    fn expr(&mut self) -> Result<Expr> {
        let value = match self.peek() {
            Token::Parameter(name) => {
                let name = name.clone();
                self.skip();
                return Ok(Expr::Parameter(name));
            }
            Token::Text(text) => Value::Text(text.clone()),
            Token::Number(_) | Token::Symbol("-") => return self.number().map(Expr::Value),
            Token::Word(word) if word.eq_ignore_ascii_case("true") => Value::Bool(true),
            Token::Word(word) if word.eq_ignore_ascii_case("false") => Value::Bool(false),
            Token::Word(word) if word.eq_ignore_ascii_case("null") => Value::Null,
            _ => return Err(self.fail()),
        };
        self.skip();
        Ok(Expr::Value(value))
    }
    fn number(&mut self) -> Result<Value> {
        let sign = if self.symbol("-") { "-" } else { "" };
        let Token::Number(digits) = self.peek() else {
            return Err(self.fail());
        };
        let text = format!("{sign}{digits}");
        self.skip();
        text.parse()
            .map(Value::Integer)
            .map_err(|_| sql_error(format!("integer {text} is out of range for type bigint")))
    }

    fn filter(&mut self) -> Result<Vec<Predicate>> {
        let mut predicates = Vec::new();
        if !self.keyword("where") {
            return Ok(predicates);
        }
        loop {
            let column = self.identifier()?;
            let test = if self.keyword("is") {
                let not = self.keyword("not");
                self.expect("null")?;
                if not { Test::IsNotNull } else { Test::IsNull }
            } else {
                let comparison = match self.peek() {
                    Token::Symbol(text) => Comparison::parse(text),
                    _ => None,
                }
                .ok_or_else(|| self.fail())?;
                self.skip();
                Test::Compare(comparison, self.expr()?)
            };
            predicates.push(Predicate { column, test });
            if !self.keyword("and") {
                return Ok(predicates);
            }
        }
    }

    fn column(&mut self) -> Result<Column> {
        let name = self.identifier()?;
        let mut size = 0;
        let kind = if self.keyword("bigint") || self.keyword("integer") || self.keyword("int") {
            "BIGINT"
        } else if self.keyword("text") {
            "TEXT"
        } else if self.keyword("varchar") {
            self.expect_symbol("(")?;
            size = match self.peek() {
                Token::Number(digits) => digits.parse().ok(),
                _ => None,
            }
            .filter(|n| (1..=MAX_TEXT).contains(n))
            .ok_or_else(|| {
                sql_error(format!(
                    "length for type varchar must be from 1 to {MAX_TEXT}"
                ))
            })?;
            self.skip();
            self.expect_symbol(")")?;
            "VARCHAR"
        } else if self.keyword("boolean") || self.keyword("bool") {
            "BOOLEAN"
        } else {
            return Err(self.fail());
        };
        let mut column = Column {
            name,
            kind: kind.into(),
            size,
            not_null: false,
            primary: false,
        };
        loop {
            if self.keyword("not") {
                self.expect("null")?;
            } else if self.keyword("primary") {
                self.expect("key")?;
                column.primary = true;
            } else {
                return Ok(column);
            }
            column.not_null = true;
        }
    }

    fn order(&mut self) -> Result<(String, bool)> {
        let column = self.identifier()?;
        let descending = self.keyword("desc");
        if !descending {
            self.keyword("asc");
        }
        Ok((column, descending))
    }

    fn tuple(&mut self) -> Result<Vec<Expr>> {
        self.expect_symbol("(")?;
        let values = self.list(Self::expr)?;
        self.expect_symbol(")")?;
        Ok(values)
    }

    fn set(&mut self) -> Result<(String, Expr)> {
        let column = self.identifier()?;
        self.expect_symbol("=")?;
        Ok((column, self.expr()?))
    }

    fn select(&mut self) -> Result<Statement> {
        let columns = if self.symbol("*") {
            None
        } else {
            Some(self.list(Self::identifier)?)
        };
        self.expect("from")?;
        let table = self.identifier()?;
        let filter = self.filter()?;
        let mut order = Vec::new();
        if self.keyword("order") {
            self.expect("by")?;
            order = self.list(Self::order)?;
        }
        let mut limit = None;
        if self.keyword("limit") {
            limit = match self.peek() {
                Token::Number(digits) => digits.parse().ok(),
                _ => None,
            };
            if limit.is_none() {
                return Err(sql_error("LIMIT needs a non-negative integer"));
            }
            self.skip();
        }
        Ok(Statement::Select {
            table,
            columns,
            filter,
            order,
            limit,
        })
    }

    fn statement(&mut self) -> Result<Statement> {
        if self.keyword("create") {
            self.expect("table")?;
            let table = self.identifier()?;
            self.expect_symbol("(")?;
            let columns = self.list(Self::column)?;
            self.expect_symbol(")")?;
            return Ok(Statement::Create { table, columns });
        }
        if self.keyword("drop") {
            self.expect("table")?;
            let if_exists = self.keyword("if");
            if if_exists {
                self.expect("exists")?;
            }
            let table = self.identifier()?;
            return Ok(Statement::Drop { table, if_exists });
        }
        if self.keyword("insert") {
            self.expect("into")?;
            let table = self.identifier()?;
            let mut columns = None;
            if self.symbol("(") {
                columns = Some(self.list(Self::identifier)?);
                self.expect_symbol(")")?;
            }
            self.expect("values")?;
            let rows = self.list(Self::tuple)?;
            return Ok(Statement::Insert {
                table,
                columns,
                rows,
            });
        }
        if self.keyword("select") {
            return self.select();
        }
        if self.keyword("update") {
            let table = self.identifier()?;
            self.expect("set")?;
            let sets = self.list(Self::set)?;
            let filter = self.filter()?;
            return Ok(Statement::Update {
                table,
                sets,
                filter,
            });
        }
        if self.keyword("delete") {
            self.expect("from")?;
            let table = self.identifier()?;
            let filter = self.filter()?;
            return Ok(Statement::Delete { table, filter });
        }
        Err(self.fail())
    }
}

/// Exactly one statement, with or without a semicolon at its end.
pub fn statement(text: &str) -> Result<Statement> {
    let mut parser = Parser {
        tokens: tokens(text)?,
        at: 0,
    };
    let statement = parser.statement()?;
    let ended = parser.symbol(";");
    match parser.peek() {
        Token::End => Ok(statement),
        _ if ended => Err(sql_error("Multi-statements aren't supported.")),
        _ => Err(parser.fail()),
    }
}
