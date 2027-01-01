//! The bodies of the messages of the CQL native protocol, versions 3 and 4.
//! https://github.com/apache/cassandra/blob/cassandra-3.11.2/doc/native_protocol_v4.spec
use super::{MAX_ANSWER, MAX_HELD, table::Table, types::Type};
use std::sync::Arc;
use tenka_sim_aws_catalog::{handover::quote, ports, store, value::Failure};

const LONGEST_TEXT: usize = u16::MAX as usize;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Cause {
    Plain,
    /// The schema is stored, but statements cannot use it.
    Schema,
    /// A bind marker has no value, which a column to write may have.
    Unset,
}

/// An ERROR message.
#[derive(Clone, Debug)]
pub struct Refusal {
    pub code: i32,
    pub text: String,
    /// What the message has beside the text.
    pub after: Vec<u8>,
    pub cause: Cause,
}
impl Refusal {
    pub fn new(code: i32, text: impl Into<String>) -> Self {
        Self {
            code,
            text: text.into(),
            after: Vec::new(),
            cause: Cause::Plain,
        }
    }
    pub fn invalid(text: impl Into<String>) -> Self {
        Self::new(0x2200, text)
    }
    pub fn syntax(text: impl Into<String>) -> Self {
        Self::new(0x2000, text)
    }
    pub fn denied(text: impl Into<String>) -> Self {
        Self::new(0x2100, text)
    }
    pub fn protocol(text: impl Into<String>) -> Self {
        Self::new(0x000a, text)
    }
    pub fn unreadable(text: impl Into<String>) -> Self {
        Self {
            cause: Cause::Schema,
            ..Self::invalid(text)
        }
    }
    pub fn unset() -> Self {
        Self {
            cause: Cause::Unset,
            ..Self::invalid("A value that is not set is accepted only for a column to write.")
        }
    }
    pub fn no_keyspace() -> Self {
        Self::invalid(
            "No keyspace has been specified. USE a keyspace, or explicitly specify keyspace.tablename",
        )
    }
    pub fn signed_out() -> Self {
        Self::new(0x0100, "The credentials are not valid in this simulator.")
    }
    /// The client would have too much in memory.
    pub fn held() -> Self {
        Self::new(
            0x1001,
            format!(
                "The simulator keeps at most {} MB of messages, schemas and answers for all clients together; nothing was changed.",
                MAX_HELD >> 20
            ),
        )
    }
    pub fn store() -> Self {
        Self::new(
            0,
            "The simulator could not use its store; nothing was changed.",
        )
    }
    pub fn damaged() -> Self {
        Self::protocol("The message is damaged.")
    }
    /// A client that broke the protocol, or did not sign in, is not heard again.
    pub fn ends(&self) -> bool {
        matches!(self.code, 0x000a | 0x0100)
    }
    pub fn body(&self) -> Vec<u8> {
        let mut out = Writer::new(0);
        out.int(i64::from(self.code));
        out.text(&self.text);
        out.write(&self.after);
        out.data
    }
}
impl From<rusqlite::Error> for Refusal {
    fn from(_: rusqlite::Error) -> Self {
        Self::store()
    }
}
impl From<store::Error> for Refusal {
    fn from(_: store::Error) -> Self {
        Self::store()
    }
}
impl From<ports::Error> for Refusal {
    fn from(error: ports::Error) -> Self {
        match error {
            ports::Error::Gone => Self::invalid("unconfigured table: it was deleted meanwhile"),
            ports::Error::Store(_) => Self::store(),
        }
    }
}
/// What a client is told about a refusal of the control plane.
impl From<&Failure> for Refusal {
    fn from(failure: &Failure) -> Self {
        let message = &failure.fault.message;
        match failure.fault.kind.as_str() {
            "denied" => Self::denied(format!(
                "The identity may not run this statement. {message}"
            )),
            "internal" => Self::store(),
            _ => Self::invalid(message),
        }
    }
}

/// The start of a text that a message repeats.
pub fn short(text: &str, most: usize) -> &str {
    match text.char_indices().nth(most) {
        Some((end, _)) => &text[..end],
        None => text,
    }
}
pub fn quoted(text: &str) -> String {
    quote(short(text, 100))
}

/// `quoted` for a text that may not be valid.
pub fn quoted_bytes(text: &[u8]) -> String {
    let (mut out, mut left) = (String::from("\""), 100);
    for chunk in text.utf8_chunks() {
        let valid = short(chunk.valid(), left);
        left -= valid.chars().count();
        let valid = quote(valid);
        out.push_str(&valid[1..valid.len() - 1]);
        for byte in chunk.invalid().iter().take(left) {
            out.push_str(&format!("\\x{byte:02x}"));
        }
        left = left.saturating_sub(chunk.invalid().len());
    }
    out + "\""
}

/// A column of an answer, or a bind marker. A batch has no table of its own,
/// so each of its markers names one.
#[derive(Clone)]
pub struct Shown {
    pub name: String,
    pub of: Arc<Type>,
    pub at: Option<Arc<Table>>,
}
impl Shown {
    pub fn new(name: impl Into<String>, of: &Arc<Type>) -> Self {
        Self {
            name: name.into(),
            of: of.clone(),
            at: None,
        }
    }
}

/// Names and values can repeat, so what an answer is made from does not limit
/// it. The writer does: it writes nothing after the first part that does not
/// fit.
pub struct Writer {
    pub data: Vec<u8>,
    pub version: u8,
    pub over: bool,
    /// Bytes that are counted as memory of the client.
    pub counted: usize,
}
impl Writer {
    pub fn new(version: u8) -> Self {
        Self {
            data: Vec::new(),
            version,
            over: false,
            counted: 0,
        }
    }
    pub fn check(&self) -> Result<(), Refusal> {
        if self.over {
            return Err(Refusal::invalid(format!(
                "An answer has at most {} MB in the simulator; nothing was changed.",
                MAX_ANSWER >> 20
            )));
        }
        Ok(())
    }
    pub fn write(&mut self, bytes: &[u8]) {
        self.over = self.over || self.data.len() + bytes.len() > MAX_ANSWER;
        if !self.over {
            self.data.extend_from_slice(bytes);
        }
    }
    pub fn short(&mut self, number: usize) {
        self.write(&(number as u16).to_be_bytes());
    }
    pub fn int(&mut self, number: i64) {
        self.write(&(number as i32).to_be_bytes());
    }
    pub fn bytes(&mut self, value: Option<&[u8]>) {
        match value {
            Some(value) => {
                self.int(value.len() as i64);
                self.write(value);
            }
            None => self.int(-1),
        }
    }
    pub fn text(&mut self, text: &str) {
        let text = &text[..text.floor_char_boundary(LONGEST_TEXT)];
        self.short(text.len());
        self.write(text.as_bytes());
    }
    fn place(&mut self, table: &Table) {
        self.text(&table.keyspace);
        self.text(&table.name);
    }
    /// Describe columns of `table`, or of their own tables when there is none.
    pub fn metadata(
        &mut self,
        table: Option<&Table>,
        columns: &[Shown],
        next: Option<&[u8]>,
        prepared: bool,
    ) {
        if columns.is_empty() && !prepared {
            self.int(4); // no metadata
            self.int(0);
            return;
        }
        self.int(i64::from(table.is_some()) | (i64::from(next.is_some()) << 1));
        self.int(columns.len() as i64);
        if next.is_some() {
            self.bytes(next);
        }
        if prepared && self.version >= 4 {
            self.int(0); // one node has every partition, so no key is named
        }
        if let Some(table) = table {
            self.place(table);
        }
        for column in columns {
            if self.over {
                return;
            }
            if table.is_none()
                && let Some(at) = &column.at
            {
                self.place(at);
            }
            self.text(&column.name);
            column.of.describe(self);
        }
    }
}

/// A value of a bind marker.
#[derive(Clone, Copy, Default)]
pub struct Bound<'m> {
    pub data: Option<&'m [u8]>,
    pub unset: bool,
}

/// Reads the body of a message. After a part that does not fit, `error` is set
/// and every further part is empty.
pub struct Reader<'m> {
    pub data: &'m [u8],
    error: Option<Refusal>,
}
impl<'m> Reader<'m> {
    pub fn new(data: &'m [u8]) -> Self {
        Self { data, error: None }
    }
    pub fn fail(&mut self, error: Refusal) {
        self.error.get_or_insert(error);
        self.data = &[];
    }
    pub fn failed(&self) -> bool {
        self.error.is_some()
    }
    pub fn check(&self) -> Result<(), Refusal> {
        match &self.error {
            Some(error) => Err(error.clone()),
            None => Ok(()),
        }
    }
    pub fn take(&mut self, size: i64) -> &'m [u8] {
        let parts = usize::try_from(size)
            .ok()
            .and_then(|size| self.data.split_at_checked(size));
        let Some((taken, rest)) = parts else {
            self.fail(Refusal::damaged());
            return &[];
        };
        self.data = rest;
        taken
    }
    fn number(&mut self, width: i64) -> u32 {
        self.take(width)
            .iter()
            .fold(0, |number, byte| number << 8 | u32::from(*byte))
    }
    pub fn byte(&mut self) -> u32 {
        self.number(1)
    }
    pub fn short(&mut self) -> usize {
        self.number(2) as usize
    }
    pub fn int(&mut self) -> i64 {
        i64::from(self.number(4) as i32)
    }
    pub fn short_bytes(&mut self) -> &'m [u8] {
        let size = self.short();
        self.take(size as i64)
    }
    pub fn long_bytes(&mut self) -> &'m [u8] {
        let size = self.int();
        self.take(size)
    }
    /// What the protocol calls a value: -1 is null and -2 is not set.
    pub fn value(&mut self) -> Bound<'m> {
        let size = self.int();
        if size < -2 {
            self.fail(Refusal::damaged());
        }
        if size < 0 {
            return Bound {
                data: None,
                unset: size == -2,
            };
        }
        Bound {
            data: Some(self.take(size)),
            unset: false,
        }
    }
    /// The values of a statement with this number of bind markers, and their
    /// names when the client names them.
    pub fn values(&mut self, named: bool, markers: usize) -> (Vec<Bound<'m>>, Option<Names<'m>>) {
        let count = self.short();
        if count > markers {
            self.fail(unequal(markers, count));
        }
        let (mut values, mut names) = (Vec::new(), Vec::new());
        for _ in 0..count {
            if self.failed() {
                break;
            }
            if named {
                names.push(self.short_bytes());
            }
            values.push(self.value());
        }
        (values, (!names.is_empty()).then_some(names))
    }
    pub fn options(&mut self, markers: usize) -> Options<'m> {
        let mut options = Options {
            level: self.short(),
            ..Options::default()
        };
        let flags = self.byte();
        if flags & 0x80 != 0 {
            self.fail(Refusal::damaged());
        }
        if flags & 0x01 != 0 {
            (options.values, options.names) = self.values(flags & 0x40 != 0, markers);
        }
        if flags & 0x04 != 0 {
            options.page = self.int();
        }
        if flags & 0x08 != 0 {
            options.state = self.value().data;
        }
        if flags & 0x10 != 0 {
            self.short(); // one node gives SERIAL to every condition
        }
        if flags & 0x20 != 0 {
            self.take(8); // a time of the client counts for tables that refuse writes
        }
        options
    }
}

pub type Names<'m> = Vec<&'m [u8]>;

pub fn unequal(markers: usize, values: usize) -> Refusal {
    Refusal::invalid(format!(
        "There were {markers} markers(?) in CQL but {values} bound variables"
    ))
}

/// The parameters of QUERY and EXECUTE.
#[derive(Default)]
pub struct Options<'m> {
    pub level: usize,
    pub values: Vec<Bound<'m>>,
    pub names: Option<Names<'m>>,
    pub page: i64,
    pub state: Option<&'m [u8]>,
}
