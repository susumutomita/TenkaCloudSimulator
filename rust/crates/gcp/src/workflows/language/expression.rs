//! What stands between ${ and }, and what its operators do.
use super::{
    functions::Function,
    number,
    value::{Fail, MAX_STRING, R, Value, finite, memory_error, overflow, quoted, quoted_char},
    value::{first, raise, type_error},
};

/// Characters.
const LONGEST: usize = 400;

/// A part of an expression.
#[derive(Debug)]
pub struct Node {
    pub what: What,
    pub args: Vec<Node>,
    /// A routine is called in it. That one can wait for its retries.
    pub waits: bool,
}

#[derive(Debug)]
pub enum What {
    Literal(Value),
    /// The name of a variable, and its place in the list of the program.
    Variable(String, usize),
    Field(String),
    Index,
    Call(String, Option<Callee>),
    List,
    Group,
    And,
    Or,
    Not,
    Negate,
    In,
    Equal,
    Unequal,
    Order(Order),
    Math(Math),
}

/// What a call runs.
#[derive(Clone, Copy, Debug)]
pub enum Callee {
    Function(&'static Function),
    /// The place of a routine in the list of the program.
    Routine(usize),
}

#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Order {
    Less,
    Most,
    More,
    Least,
}
#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Math {
    Add,
    Subtract,
    Multiply,
    Divide,
    Floor,
    Modulo,
}

impl Node {
    pub fn new(what: What, args: Vec<Node>) -> Self {
        Self {
            what,
            args,
            waits: false,
        }
    }
    /// The name that a chain of fields spells, such as http.default_retry.
    pub fn dotted(&self) -> Option<String> {
        match &self.what {
            What::Variable(name, _) => Some(name.clone()),
            What::Field(name) => Some(self.args.first()?.dotted()? + "." + name),
            _ => None,
        }
    }
}

#[derive(Clone, Debug, PartialEq)]
enum Kind {
    Name,
    Literal,
    /// An operator, with its own text, and the end.
    Sign(&'static str),
}
struct Token<'a> {
    kind: Kind,
    text: &'a str,
    literal: Value,
}

const WORDS: &[(&str, &str)] = &[
    ("true", ""),
    ("false", ""),
    ("null", ""),
    ("and", "and"),
    ("or", "or"),
    ("not", "not"),
    ("in", "in"),
];
/// A word that is no name: in small letters, in large ones, and a constant also
/// with a large first letter.
fn word(text: &str) -> Option<(Kind, Value)> {
    let (name, sign) = WORDS.iter().find(|(w, _)| w.eq_ignore_ascii_case(text))?;
    let small = |text: &str| text.bytes().all(|b| b.is_ascii_lowercase());
    let large = text.bytes().all(|b| b.is_ascii_uppercase());
    let title = sign.is_empty() && small(&text[1..]);
    if !(small(text) || large || title) {
        return None;
    }
    Some(match *name {
        "true" => (Kind::Literal, Value::Bool(true)),
        "false" => (Kind::Literal, Value::Bool(false)),
        "null" => (Kind::Literal, Value::Null),
        _ => (Kind::Sign(sign), Value::Null),
    })
}

const SIGNS: &[&str] = &[
    "==", "!=", "<=", ">=", "//", "+", "-", "*", "/", "%", "(", ")", "[", "]", ".", ",", "<", ">",
];
const END: Kind = Kind::Sign("end");

/// Reads the text between ${ and }.
pub fn parse(text: &str) -> Result<Node, String> {
    if text.chars().nth(LONGEST).is_some() {
        return Err(format!("the expression has more than {LONGEST} characters"));
    }
    let tokens = scan(text)?;
    let mut parser = Parser { tokens, next: 0 };
    let node = parser.read()?;
    if parser.peek().kind != END {
        return Err(parser.unexpected());
    }
    Ok(node)
}

fn is_name(c: u8) -> bool {
    c == b'_' || c.is_ascii_alphanumeric()
}

fn scan(text: &str) -> Result<Vec<Token<'_>>, String> {
    let bytes = text.as_bytes();
    let mut tokens = Vec::new();
    let mut at = 0;
    while let Some(c) = bytes.get(at).copied() {
        let from = at;
        let digit = |at: usize| bytes.get(at).is_some_and(u8::is_ascii_digit);
        let (kind, literal) = if b" \t\n\r".contains(&c) {
            at += 1;
            continue;
        } else if is_name(c) && !digit(at) {
            at += bytes[at..].iter().take_while(|c| is_name(**c)).count();
            word(&text[from..at]).unwrap_or((Kind::Name, Value::Null))
        } else if digit(at) || c == b'.' && digit(at + 1) {
            let in_number = |at: usize| match bytes.get(at) {
                Some(b'0'..=b'9' | b'.' | b'e' | b'E') => true,
                Some(b'+' | b'-') => matches!(bytes[at - 1], b'e' | b'E'),
                _ => false,
            };
            while in_number(at) {
                at += 1;
            }
            (Kind::Literal, constant(&text[from..at])?)
        } else if c == b'"' {
            at += 1;
            while bytes.get(at).is_some_and(|c| *c != b'"') {
                at += if bytes[at] == b'\\' { 2 } else { 1 };
            }
            if at >= bytes.len() {
                return Err("a string in the expression has no end".into());
            }
            at += 1;
            let s = unquote(&text[from + 1..at - 1])?;
            (Kind::Literal, Value::text(&s))
        } else {
            let sign = SIGNS.iter().find(|sign| text[at..].starts_with(**sign));
            let Some(sign) = sign else {
                let c = text[at..].chars().next().unwrap_or_default();
                let c = quoted_char(c);
                return Err(format!("unexpected character {c} in the expression"));
            };
            at += sign.len();
            (Kind::Sign(sign), Value::Null)
        };
        tokens.push(Token {
            kind,
            text: &text[from..at],
            literal,
        });
    }
    tokens.push(Token {
        kind: END,
        text: "end",
        literal: Value::Null,
    });
    Ok(tokens)
}

fn constant(text: &str) -> Result<Value, String> {
    let (value, what) = if text.contains(['.', 'e', 'E']) {
        (number::double(text).map(Value::Double), "a double")
    } else {
        let n = number::integer(text).map(Value::Int);
        (n, "an integer of 64 bits")
    };
    value.ok_or_else(|| format!("{} is not {what}", first(text, 40)))
}

fn unquote(text: &str) -> Result<String, String> {
    let mut out = String::new();
    let mut rest = text;
    while let Some(at) = rest.find('\\') {
        out.push_str(&rest[..at]);
        // Go looks at the next byte, also of a longer character.
        let next = rest.as_bytes().get(at + 1).copied().unwrap_or(0);
        let mut passed = at + 2;
        out.push(match next {
            b'"' | b'\\' | b'/' | b'\'' => char::from(next),
            b'n' => '\n',
            b't' => '\t',
            b'r' => '\r',
            b'u' => {
                let Some(digits) = rest.as_bytes().get(at + 2..at + 6) else {
                    return Err("a string in the expression has an incomplete \\u escape".into());
                };
                passed += 4;
                let code = digits.iter().try_fold(0, |code, digit| {
                    Some(code * 16 + char::from(*digit).to_digit(16)?)
                });
                let Some(c) = code.and_then(char::from_u32) else {
                    return Err(
                        "a string in the expression has a \\u escape that is not a character"
                            .into(),
                    );
                };
                c
            }
            other => {
                return Err(format!(
                    "a string in the expression has the unknown escape \\{}",
                    char::from(other)
                ));
            }
        });
        rest = &rest[passed..];
    }
    Ok(out + rest)
}

struct Parser<'a> {
    tokens: Vec<Token<'a>>,
    next: usize,
}
type Parsed = Result<Node, String>;

/// How tight a binary operator binds, and what it does.
fn binary(kind: &Kind) -> Option<(u8, What)> {
    let Kind::Sign(sign) = kind else {
        return None;
    };
    Some(match *sign {
        "or" => (0, What::Or),
        "and" => (1, What::And),
        "<" => (2, What::Order(Order::Less)),
        "<=" => (2, What::Order(Order::Most)),
        ">" => (2, What::Order(Order::More)),
        ">=" => (2, What::Order(Order::Least)),
        "==" => (2, What::Equal),
        "!=" => (2, What::Unequal),
        "in" => (2, What::In),
        "+" => (3, What::Math(Math::Add)),
        "-" => (3, What::Math(Math::Subtract)),
        "*" => (4, What::Math(Math::Multiply)),
        "/" => (4, What::Math(Math::Divide)),
        "//" => (4, What::Math(Math::Floor)),
        "%" => (4, What::Math(Math::Modulo)),
        _ => return None,
    })
}

/// What surrounds a part of an expression.
enum Open {
    /// An operator in front of its operand.
    Before(What),
    /// An operator with its level and what stands left of it.
    Between(u8, What, Node),
    Group,
    Index(Node),
    /// A list or a call up to the closing sign, with the items before.
    Items(What, &'static str, Vec<Node>),
}

impl Parser<'_> {
    fn peek(&self) -> &Token<'_> {
        // The last token is the end, and nothing passes it.
        &self.tokens[self.next.min(self.tokens.len() - 1)]
    }
    fn take(&mut self, sign: &'static str) -> bool {
        let found = self.peek().kind == Kind::Sign(sign);
        self.next += usize::from(found);
        found
    }
    fn want(&mut self, sign: &'static str) -> Result<(), String> {
        if self.take(sign) {
            return Ok(());
        }
        Err(format!(
            "expected {}, not {}, in the expression",
            quoted(sign, usize::MAX),
            quoted(self.peek().text, usize::MAX)
        ))
    }
    fn unexpected(&self) -> String {
        let text = quoted(self.peek().text, usize::MAX);
        format!("unexpected {text} in the expression")
    }

    /// Reads an expression up to what cannot belong to it. What surrounds the
    /// part that is read stands in a list, so that no nesting is too deep.
    fn read(&mut self) -> Parsed {
        let mut open = Vec::new();
        'operand: loop {
            let token = self.peek();
            let what = match &token.kind {
                Kind::Literal => What::Literal(token.literal.clone()),
                Kind::Name => What::Variable(token.text.into(), 0),
                Kind::Sign("[") if self.tokens[self.next + 1].kind == Kind::Sign("]") => {
                    self.next += 1;
                    What::List
                }
                Kind::Sign(sign) => {
                    open.push(match *sign {
                        "not" => Open::Before(What::Not),
                        "-" => Open::Before(What::Negate),
                        "(" => Open::Group,
                        "[" => Open::Items(What::List, "]", Vec::new()),
                        _ => return Err(self.unexpected()),
                    });
                    self.next += 1;
                    continue;
                }
            };
            self.next += 1;
            let mut node = Node::new(what, Vec::new());
            loop {
                if self.take(".") {
                    node = Node::new(self.field()?, vec![node]);
                    continue;
                }
                if self.take("[") {
                    open.push(Open::Index(node));
                    continue 'operand;
                }
                if self.take("(") {
                    let Some(name) = node.dotted() else {
                        return Err("only a function can be called in an expression".into());
                    };
                    let what = What::Call(name, None);
                    if !self.take(")") {
                        open.push(Open::Items(what, ")", Vec::new()));
                        continue 'operand;
                    }
                    node = Node::new(what, Vec::new());
                    continue;
                }
                let next = binary(&self.peek().kind);
                let least = next.as_ref().map_or(0, |(level, _)| *level);
                // The operators that bind tighter, or as tight and came first.
                while let Some(before) = open.pop_if(|o| match o {
                    Open::Before(_) => true,
                    Open::Between(level, ..) => *level >= least,
                    _ => false,
                }) {
                    node = match before {
                        Open::Between(_, what, left) => Node::new(what, vec![left, node]),
                        Open::Before(what) => Node::new(what, vec![node]),
                        _ => node,
                    };
                }
                if let Some((level, what)) = next {
                    self.next += 1;
                    open.push(Open::Between(level, what, node));
                    continue 'operand;
                }
                node = match open.pop() {
                    None => return Ok(node),
                    Some(Open::Index(list)) => {
                        self.want("]")?;
                        Node::new(What::Index, vec![list, node])
                    }
                    Some(Open::Items(what, closing, mut all)) => {
                        all.push(node);
                        if !self.take(closing) {
                            self.want(",")?;
                            open.push(Open::Items(what, closing, all));
                            continue 'operand;
                        }
                        Node::new(what, all)
                    }
                    // A group ends a chain of names, so (a).b is a field and not
                    // a function.
                    Some(_) => {
                        self.want(")")?;
                        Node::new(What::Group, vec![node])
                    }
                };
            }
        }
    }
    fn field(&mut self) -> Result<What, String> {
        let token = self.peek();
        if token.kind != Kind::Name && word(token.text).is_none() {
            let text = quoted(token.text, usize::MAX);
            return Err(format!("expected a field after the dot, not {text}"));
        }
        let what = What::Field(token.text.into());
        self.next += 1;
        Ok(what)
    }
}

pub fn position(key: &Value, length: usize) -> R<usize> {
    let Value::Int(i) = key else {
        let kind = key.kind();
        return type_error(format!(
            "The index of a list must be an integer; got: {kind}"
        ));
    };
    match usize::try_from(*i) {
        Ok(at) if at < length => Ok(at),
        _ => raise(
            &["IndexError", "LookupError"],
            format!("IndexError: index out of range: {i} of {length} elements"),
        ),
    }
}

/// Compares two values. None is for types that cannot be compared.
pub fn same(a: &Value, b: &Value) -> Option<bool> {
    Some(match (a, b) {
        (Value::Null, b) => b.is_null(),
        (a, Value::Null) => a.is_null(),
        (Value::Int(a), Value::Int(b)) => a == b,
        (Value::Text(a), Value::Text(b)) => a == b,
        (Value::Bool(a), Value::Bool(b)) => a == b,
        (a, b) => a.double()? == b.double()?,
    })
}

pub fn ordered(order: Order, a: &Value, b: &Value) -> R<bool> {
    let (Some(x), Some(y)) = (a.double(), b.double()) else {
        let sign = match order {
            Order::Less => "<",
            Order::Most => "<=",
            Order::More => ">",
            Order::Least => ">=",
        };
        return type_error(format!(
            "The operands of '{sign}' must be numbers; got: {} and {}",
            a.kind(),
            b.kind()
        ));
    };
    let (less, equal) = match (a, b) {
        (Value::Int(a), Value::Int(b)) => (a < b, a == b),
        _ => (x < y, x == y),
    };
    Ok(match order {
        Order::Less => less,
        Order::Most => less || equal,
        Order::More => !less && !equal,
        Order::Least => !less,
    })
}

/// A value as + and string() write it. None is for a type that they refuse.
pub fn written(v: &Value) -> Option<String> {
    match v {
        Value::Text(text) => Some(text.as_ref().into()),
        Value::Bool(b) => Some(b.to_string()),
        Value::Int(n) => Some(n.to_string()),
        Value::Double(f) => Some(number::text(*f)),
        _ => None,
    }
}

/// Adds two texts, or a text and what can be written as one.
pub fn joined(a: &Value, b: &Value) -> R<String> {
    let (Some(x), Some(y)) = (written(a), written(b)) else {
        return type_error(format!("Cannot add {} and {}", a.kind(), b.kind()));
    };
    if x.len() + y.len() > MAX_STRING {
        return memory_error(format!(
            "The string is larger than the limit of {MAX_STRING} bytes"
        ));
    }
    Ok(x + &y)
}

pub fn arithmetic(math: Math, a: &Value, b: &Value) -> R<Value> {
    let (Some(x), Some(y)) = (a.double(), b.double()) else {
        let sign = match math {
            Math::Add => "+",
            Math::Subtract => "-",
            Math::Multiply => "*",
            Math::Divide => "/",
            Math::Floor => "//",
            Math::Modulo => "%",
        };
        let (a, b) = (a.kind(), b.kind());
        return type_error(format!("Cannot use '{sign}' with {a} and {b}"));
    };
    if y == 0.0 && matches!(math, Math::Divide | Math::Floor | Math::Modulo) {
        return raise(
            &["ZeroDivisionError", "ArithmeticError"],
            "ZeroDivisionError: division by zero".into(),
        );
    }
    if let (Value::Int(i), Value::Int(j)) = (a, b)
        && math != Math::Divide
    {
        let result = match math {
            Math::Add => i.checked_add(*j),
            Math::Subtract => i.checked_sub(*j),
            Math::Multiply => i.checked_mul(*j),
            Math::Modulo => Some(i.wrapping_rem(*j)),
            _ => i.checked_div(*j).map(|q| {
                let down = i % j != 0 && (*i < 0) != (*j < 0);
                q - i64::from(down)
            }),
        };
        return result.map(Value::Int).map_or_else(overflow, Ok);
    }
    finite(match math {
        Math::Add => x + y,
        Math::Subtract => x - y,
        Math::Multiply => x * y,
        Math::Divide => x / y,
        Math::Floor => (x / y).floor(),
        Math::Modulo => x % y,
    })
}

pub fn valid_name(name: &str) -> bool {
    !name.is_empty()
        && name.len() <= 256
        && !name.as_bytes()[0].is_ascii_digit()
        && name.bytes().all(is_name)
}

/// The error of a part that the build refuses, should it run anyway.
pub fn misplaced<T>() -> R<T> {
    Err(Fail::Broken(
        "the workflow was built with a part that cannot run".into(),
    ))
}
