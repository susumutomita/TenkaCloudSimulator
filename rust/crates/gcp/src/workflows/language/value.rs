//! The values of a workflow and the errors that it can catch.
use std::{
    cell::{Cell, OnceCell, RefCell},
    collections::BTreeMap,
    rc::Rc,
    sync::Arc,
};

/// What a variable holds. A list or a map never changes after it was made, so
/// an assignment copies nothing and a change makes a new one.
#[derive(Clone, Debug)]
pub enum Value {
    Null,
    Bool(bool),
    Int(i64),
    Double(f64),
    Text(Arc<str>),
    Bytes(Arc<[u8]>),
    List(Arc<List>),
    Map(Arc<Map>),
}

/// The size and the depth are known when it is made, which keeps every later
/// check cheap.
#[derive(Debug)]
pub struct List {
    pub items: Vec<Value>,
    size: usize,
    depth: usize,
}
#[derive(Debug)]
pub struct Map {
    pub members: BTreeMap<String, Value>,
    size: usize,
    depth: usize,
}

impl List {
    pub fn size(&self) -> usize {
        self.size
    }
}

/// The most bytes of all variables, and of any one value.
pub const MAX_DATA: usize = 512 << 10;
pub const MAX_STRING: usize = 256 << 10;
/// Lists and maps in one another, as in protobuf JSON.
pub const MAX_DEPTH: usize = 100;
/// The size of a number, and of a list or a map without its elements.
pub const WORD: usize = 8;

impl Value {
    pub fn size(&self) -> usize {
        match self {
            Self::Text(text) => WORD + text.len(),
            Self::Bytes(bytes) => WORD + bytes.len(),
            Self::List(list) => list.size,
            Self::Map(map) => map.size,
            _ => WORD,
        }
    }
    pub fn depth(&self) -> usize {
        match self {
            Self::List(list) => list.depth,
            Self::Map(map) => map.depth,
            _ => 0,
        }
    }
    pub fn kind(&self) -> &'static str {
        match self {
            Self::Null => "null",
            Self::Bool(_) => "boolean",
            Self::Int(_) => "integer",
            Self::Double(_) => "double",
            Self::Text(_) => "string",
            Self::Bytes(_) => "bytes",
            Self::List(_) => "list",
            Self::Map(_) => "map",
        }
    }
    pub fn double(&self) -> Option<f64> {
        match self {
            Self::Int(n) => Some(*n as f64),
            Self::Double(f) => Some(*f),
            _ => None,
        }
    }
    pub fn is_null(&self) -> bool {
        matches!(self, Self::Null)
    }
    pub fn text(text: &str) -> Self {
        Self::Text(text.into())
    }
    pub fn list(items: Vec<Self>) -> R<Self> {
        let size = WORD + items.iter().map(Self::size).sum::<usize>();
        let depth = 1 + items.iter().map(Self::depth).max().unwrap_or(0);
        fits(size, depth)?;
        Ok(Self::List(Arc::new(List { items, size, depth })))
    }
    pub fn map(members: BTreeMap<String, Self>) -> R<Self> {
        let each = members.iter().map(|(name, v)| WORD + name.len() + v.size());
        let size = WORD + each.sum::<usize>();
        let depth = 1 + members.values().map(Self::depth).max().unwrap_or(0);
        fits(size, depth)?;
        Ok(Self::Map(Arc::new(Map {
            members,
            size,
            depth,
        })))
    }
    pub fn string(text: impl Into<Arc<str>> + AsRef<str>) -> R<Self> {
        if text.as_ref().len() > MAX_STRING {
            return memory_error(format!(
                "The string is larger than the limit of {MAX_STRING} bytes"
            ));
        }
        Ok(Self::Text(text.into()))
    }
}

/// Refuses a value that no variable can hold.
pub fn fits(size: usize, depth: usize) -> R<()> {
    if size > MAX_DATA {
        return memory_error(format!(
            "The value is larger than the memory limit of {MAX_DATA} bytes"
        ));
    }
    if depth > MAX_DEPTH {
        return value_error(format!(
            "The simulator holds at most {MAX_DEPTH} lists and maps in one another"
        ));
    }
    Ok(())
}

/// Where a value stands in the source.
#[derive(Clone, Copy, Debug, Default)]
pub struct Place {
    pub line: i64,
    pub column: i64,
    pub length: i64,
}

/// An error of a workflow. Its parts that change do so while it leaves the
/// steps around it, and the whole run has one of them for the end.
#[derive(Debug)]
pub struct Fault {
    /// What a workflow raised, or a map with a message and tags.
    pub payload: Value,
    /// The first line of the context.
    pub text: String,
    pub at: Cell<Place>,
    pub trace: RefCell<Vec<super::Frame>>,
    /// The routine that it is in has its frame in trace.
    pub framed: Cell<bool>,
    /// The execution fails: no try catches this.
    pub last: bool,
    /// The payload as the history has it.
    short: OnceCell<String>,
}

/// Why a part of a run ends.
#[derive(Clone, Debug)]
pub enum Fail {
    Raised(Rc<Fault>),
    Halted,
    Broken(Rc<str>),
}
pub type R<T> = Result<T, Fail>;

impl Fault {
    pub fn new(payload: Value, text: String, at: Place, last: bool) -> Self {
        Self {
            payload,
            text,
            at: Cell::new(at),
            trace: RefCell::default(),
            framed: Cell::new(false),
            last,
            short: OnceCell::new(),
        }
    }
    pub fn tagged(tags: &[&str], text: String, last: bool) -> Self {
        let tags = tags.iter().map(|tag| Value::text(tag)).collect();
        let members = [
            ("message".to_owned(), Value::text(&text)),
            ("tags".to_owned(), Value::list(tags).unwrap_or(Value::Null)),
        ];
        let payload = Value::map(members.into()).unwrap_or(Value::Null);
        Self::new(payload, text, Place::default(), last)
    }
    /// The stack trace as a text.
    pub fn context(&self) -> String {
        context(&self.text, &self.trace.borrow())
    }
    /// The payload for the history, where it is kept short.
    pub fn brief(&self) -> String {
        let make = || {
            if self.payload.size() <= 2000
                && let Ok(whole) = super::json::encode(&self.payload, "", "")
                && whole.len() <= 4000
            {
                return whole;
            }
            super::json::text(&cut(&self.text, 500))
        };
        self.short.get_or_init(make).clone()
    }
}

pub fn context(text: &str, trace: &[super::Frame]) -> String {
    let mut all = text.to_owned();
    for f in trace {
        all += &format!(
            "\nin step {}, routine {}, line: {}",
            quoted(&f.step, usize::MAX),
            quoted(&f.routine, usize::MAX),
            f.line
        );
    }
    all
}

/// Shortens a text to about so many bytes.
pub fn cut(text: &str, most: usize) -> String {
    if text.len() <= most {
        return text.into();
    }
    format!("{}...", &text[..text.floor_char_boundary(most)])
}

pub fn first(text: &str, most: usize) -> String {
    text.chars().take(most).collect()
}

/// The first characters of a text as Go's %q writes them.
pub fn quoted(text: &str, most: usize) -> String {
    let mut out = String::from("\"");
    for c in text.chars().take(most) {
        if c == '"' {
            out.push('\\');
            out.push(c);
        } else {
            escape(c, &mut out);
        }
    }
    out.push('"');
    out
}
/// A character as Go's %q writes it.
pub fn quoted_char(c: char) -> String {
    let mut out = String::from("'");
    if c == '\'' {
        out.push('\\');
        out.push(c);
    } else {
        escape(c, &mut out);
    }
    out.push('\'');
    out
}
fn escape(c: char, out: &mut String) {
    let code = u32::from(c);
    match c {
        '\\' => out.push_str("\\\\"),
        '\x07' => out.push_str("\\a"),
        '\x08' => out.push_str("\\b"),
        '\x0C' => out.push_str("\\f"),
        '\n' => out.push_str("\\n"),
        '\r' => out.push_str("\\r"),
        '\t' => out.push_str("\\t"),
        '\x0B' => out.push_str("\\v"),
        ' '..='~' => out.push(c),
        '\0'..='\x7F' => out.push_str(&format!("\\x{code:02x}")),
        c if printable(c) => out.push(c),
        _ if code < 0x10000 => out.push_str(&format!("\\u{code:04x}")),
        _ => out.push_str(&format!("\\U{code:08x}")),
    }
}
fn printable(c: char) -> bool {
    static SIGNS: std::sync::OnceLock<Option<regex::Regex>> = std::sync::OnceLock::new();
    SIGNS
        .get_or_init(|| regex::Regex::new(r"^[\pL\pM\pN\pP\pS]$").ok())
        .as_ref()
        .is_some_and(|signs| signs.is_match(c.encode_utf8(&mut [0; 4])))
}

pub fn raise<T>(tags: &[&str], text: String) -> R<T> {
    Err(Fail::Raised(Rc::new(Fault::tagged(tags, text, false))))
}
pub fn type_error<T>(text: impl Into<String>) -> R<T> {
    raise(&["TypeError"], text.into())
}
pub fn value_error<T>(text: impl Into<String>) -> R<T> {
    raise(&["ValueError"], text.into())
}
pub fn key_error<T>(text: String) -> R<T> {
    raise(&["KeyError", "LookupError"], format!("KeyError: {text}"))
}
pub fn memory_error<T>(text: String) -> R<T> {
    raise(&["MemoryLimitExceededError", "ResourceLimitError"], text)
}
pub fn overflow<T>() -> R<T> {
    let text = "OverflowError: the result does not fit into a number";
    raise(&["OverflowError", "ArithmeticError"], text.into())
}
pub fn finite(f: f64) -> R<Value> {
    if f.is_finite() {
        Ok(Value::Double(f))
    } else {
        overflow()
    }
}
