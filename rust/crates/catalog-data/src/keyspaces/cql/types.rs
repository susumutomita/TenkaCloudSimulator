//! The data types of the Cassandra Query Language.
use super::{
    PER_TERM,
    wire::{Refusal, Writer, short},
};
use crate::keyspaces::{checks::objects, names::lower};
use std::{collections::BTreeMap, fmt, sync::Arc};
use tenka_sim_aws_catalog::{attach::text, handover::quote, store::Row};

/// Parts of the types of one table, with every use of a user-defined type.
pub const MAX_NODES: usize = 5_000;
const MAX_DEPTH: usize = 64;

macro_rules! scalars {
    ($($kind:ident $name:literal $code:literal $width:literal),* $(,)?) => {
        #[derive(Clone, Copy, Debug, PartialEq, Eq)]
        pub enum Scalar { $($kind),* }
        impl Scalar {
            fn named(name: &str) -> Option<Self> {
                match name { $($name => Some(Self::$kind),)* _ => None }
            }
            fn name(self) -> &'static str {
                match self { $(Self::$kind => $name),* }
            }
            /// The type code of the native protocol.
            fn code(self) -> usize {
                match self { $(Self::$kind => $code),* }
            }
            /// The length of every value, or 0 when values differ in length.
            pub fn width(self) -> usize {
                match self { $(Self::$kind => $width),* }
            }
        }
    };
}
scalars! {
    Ascii "ascii" 0x01 0,
    Bigint "bigint" 0x02 8,
    Blob "blob" 0x03 0,
    Boolean "boolean" 0x04 1,
    Counter "counter" 0x05 8,
    Decimal "decimal" 0x06 0,
    Double "double" 0x07 8,
    Float "float" 0x08 4,
    Int "int" 0x09 4,
    Timestamp "timestamp" 0x0b 8,
    Uuid "uuid" 0x0c 16,
    Text "text" 0x0d 0,
    Varchar "varchar" 0x0d 0,
    Varint "varint" 0x0e 0,
    Timeuuid "timeuuid" 0x0f 16,
    Inet "inet" 0x10 0,
    Date "date" 0x11 4,
    Time "time" 0x12 8,
    Smallint "smallint" 0x13 2,
    Tinyint "tinyint" 0x14 1,
}
impl Scalar {
    /// The name of a type that version 3 of the protocol has no code for.
    fn class(self) -> Option<&'static str> {
        Some(match self {
            Self::Date => "SimpleDateType",
            Self::Time => "TimeType",
            Self::Smallint => "ShortType",
            Self::Tinyint => "ByteType",
            _ => return None,
        })
    }
}

#[derive(Debug)]
pub struct Defined {
    pub keyspace: String,
    pub name: String,
    pub fields: Vec<String>,
    /// Where each field is in a value.
    pub places: BTreeMap<String, usize>,
}

#[derive(Clone, Debug)]
pub enum Shape {
    Scalar(Scalar),
    List,
    Set,
    Map,
    Tuple,
    Defined(Arc<Defined>),
}

#[derive(Clone, Debug)]
pub struct Type {
    pub shape: Shape,
    pub frozen: bool,
    /// The types of the parts of a collection, a tuple or a user-defined type.
    pub items: Vec<Arc<Type>>,
    pub nodes: usize,
    /// How deep the items below it go.
    levels: usize,
}
impl Type {
    pub fn scalar(scalar: Scalar) -> Arc<Self> {
        Arc::new(Self {
            shape: Shape::Scalar(scalar),
            frozen: false,
            items: Vec::new(),
            nodes: 1,
            levels: 0,
        })
    }
    pub fn is(&self, scalar: Scalar) -> bool {
        matches!(self.shape, Shape::Scalar(own) if own == scalar)
    }
    pub fn is_scalar(&self) -> bool {
        matches!(self.shape, Shape::Scalar(_))
    }
    /// A value of several parts that statements could change one by one.
    pub fn is_open(&self) -> bool {
        !self.is_scalar() && !self.frozen
    }
    /// How many parts an element of a collection has. A tuple and a
    /// user-defined type have none: each part has a type and place of its own.
    pub fn stride(&self) -> usize {
        match self.shape {
            Shape::List | Shape::Set => 1,
            Shape::Map => 2,
            _ => 0,
        }
    }
    /// The type of a part of a value.
    pub fn item(&self, place: usize) -> &Arc<Self> {
        &self.items[place % self.items.len()]
    }

    /// Write the type as the native protocol describes it.
    pub fn describe(&self, out: &mut Writer) {
        match &self.shape {
            Shape::Scalar(scalar) => match scalar.class().filter(|_| out.version < 4) {
                Some(class) => {
                    out.short(0);
                    out.text(&format!("org.apache.cassandra.db.marshal.{class}"));
                }
                None => out.short(scalar.code()),
            },
            Shape::List => out.short(0x20),
            Shape::Map => out.short(0x21),
            Shape::Set => out.short(0x22),
            Shape::Tuple => {
                out.short(0x31);
                out.short(self.items.len());
            }
            Shape::Defined(defined) => {
                out.short(0x30);
                out.text(&defined.keyspace);
                out.text(&defined.name);
                out.short(self.items.len());
                for (field, item) in defined.fields.iter().zip(&self.items) {
                    out.text(field);
                    item.describe(out);
                }
                return;
            }
        }
        for item in &self.items {
            item.describe(out);
        }
    }
}
impl fmt::Display for Type {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        if self.frozen {
            f.write_str("frozen<")?;
        }
        let name = match &self.shape {
            Shape::Scalar(scalar) => scalar.name(),
            Shape::List => "list",
            Shape::Set => "set",
            Shape::Map => "map",
            Shape::Tuple => "tuple",
            Shape::Defined(defined) => &defined.name,
        };
        f.write_str(name)?;
        if !self.is_scalar() && !matches!(self.shape, Shape::Defined(_)) {
            for (i, item) in self.items.iter().enumerate() {
                write!(f, "{}{item}", if i == 0 { "<" } else { ", " })?;
            }
            f.write_str(">")?;
        }
        if self.frozen {
            f.write_str(">")?;
        }
        Ok(())
    }
}

/// Where user-defined types come from, and who pays for them.
pub trait Source {
    fn load(&mut self, name: &str) -> Result<Option<Row>, Refusal>;
    /// Count bytes that the types take in memory.
    fn keep(&mut self, bytes: usize) -> Result<(), Refusal>;
}
/// A place without user-defined types.
pub struct Nowhere;
impl Source for Nowhere {
    fn load(&mut self, _: &str) -> Result<Option<Row>, Refusal> {
        Ok(None)
    }
    fn keep(&mut self, _: usize) -> Result<(), Refusal> {
        Ok(())
    }
}

/// The types of one keyspace. A user-defined type is read and made once, when
/// something first names it, so the work grows neither with the paths to it
/// nor with the types that nothing names.
#[derive(Default)]
pub struct Types {
    keyspace: String,
    /// None while a type is being made, and when it cannot be.
    made: BTreeMap<String, Option<Arc<Type>>>,
    /// Parts of data types that were made since they were last counted.
    pub parts: usize,
}

fn unreadable() -> Refusal {
    Refusal::unreadable("The simulator cannot read a data type of this table.")
}

/// Words and brackets, each with what follows it.
fn words(text: &str) -> Vec<String> {
    let mut words = Vec::new();
    let mut word = String::new();
    for c in lower(text).chars() {
        let sign = matches!(c, '<' | '>' | ',');
        if (sign || c.is_whitespace()) && !word.is_empty() {
            words.push(std::mem::take(&mut word));
        }
        if sign {
            words.push(c.into());
        } else if !c.is_whitespace() {
            word.push(c);
        }
    }
    if !word.is_empty() {
        words.push(word);
    }
    words
}

impl Types {
    pub fn of(keyspace: &str) -> Self {
        Self {
            keyspace: keyspace.into(),
            ..Self::default()
        }
    }

    pub fn parse(&mut self, text: &str, source: &mut dyn Source) -> Result<Arc<Type>, Refusal> {
        let words = words(text);
        let (made, rest) = self.next(&words, 0, source)?;
        if !rest.is_empty() {
            return Err(Refusal::unreadable(format!(
                "The simulator cannot read the data type {}.",
                quote(short(text, 200))
            )));
        }
        Ok(made)
    }

    fn next<'w>(
        &mut self,
        words: &'w [String],
        depth: usize,
        source: &mut dyn Source,
    ) -> Result<(Arc<Type>, &'w [String]), Refusal> {
        let (word, mut rest) = words
            .split_first()
            .filter(|_| depth <= MAX_DEPTH)
            .ok_or_else(unreadable)?;
        self.parts += 1;
        if rest.first().is_none_or(|next| next != "<") {
            let made = match Scalar::named(word) {
                Some(scalar) => Type::scalar(scalar),
                None => self.defined(word, depth, source)?,
            };
            return Ok((made, rest));
        }
        let mut made = Type {
            shape: Shape::Tuple,
            frozen: false,
            items: Vec::new(),
            nodes: 1,
            levels: 0,
        };
        loop {
            let (item, left) = self.next(&rest[1..], depth + 1, source)?;
            made.nodes += item.nodes;
            made.levels = made.levels.max(item.levels + 1);
            made.items.push(item);
            rest = left;
            match rest.first().map(String::as_str) {
                Some(",") => {}
                Some(">") => break,
                _ => return Err(unreadable()),
            }
        }
        if made.nodes > MAX_NODES {
            return Err(unreadable());
        }
        made.shape = match (word.as_str(), made.items.len()) {
            ("frozen", 1) => {
                let mut inner = made.items[0].as_ref().clone();
                inner.frozen = !inner.items.is_empty();
                inner.levels = made.levels;
                return Ok((Arc::new(inner), &rest[1..]));
            }
            ("list", 1) => Shape::List,
            ("set", 1) => Shape::Set,
            ("map", 2) => Shape::Map,
            ("tuple", _) => Shape::Tuple,
            _ => return Err(unreadable()),
        };
        Ok((Arc::new(made), &rest[1..]))
    }

    /// Whether a user-defined type can be made does not depend on the place
    /// that names it. Whether it can be there does.
    fn defined(
        &mut self,
        name: &str,
        depth: usize,
        source: &mut dyn Source,
    ) -> Result<Arc<Type>, Refusal> {
        let made = match self.made.get(name) {
            Some(Some(made)) => made.clone(),
            tried => {
                let row = if tried.is_some() {
                    None
                } else {
                    source.load(name)?
                };
                self.define(name, row, source)?
            }
        };
        if depth + made.levels > MAX_DEPTH {
            return Err(unreadable());
        }
        Ok(made)
    }

    /// Rows of earlier releases may name a type that does not exist, or one
    /// that names itself.
    fn define(
        &mut self,
        name: &str,
        row: Option<Row>,
        source: &mut dyn Source,
    ) -> Result<Arc<Type>, Refusal> {
        let keyspace = self.keyspace.clone();
        let Some(row) = row else {
            return Err(Refusal::unreadable(format!(
                "The user-defined type {keyspace}.{name} does not exist or names itself."
            )));
        };
        self.made.insert(name.into(), None);
        let outer = std::mem::replace(&mut self.parts, 1);
        let fields = self.fields(keyspace, name, &row, source);
        let parts = std::mem::replace(&mut self.parts, outer);
        let made = Arc::new(fields?);
        self.made.insert(name.into(), Some(made.clone()));
        source.keep(parts * PER_TERM)?;
        Ok(made)
    }

    fn fields(
        &mut self,
        keyspace: String,
        name: &str,
        row: &Row,
        source: &mut dyn Source,
    ) -> Result<Type, Refusal> {
        let (mut fields, mut places) = (Vec::new(), BTreeMap::new());
        let (mut items, mut nodes, mut levels) = (Vec::new(), 1, 0);
        for field in objects(row.document.get("fieldDefinitions")) {
            let words = words(text(field, "type"));
            let (item, rest) = self.next(&words, 1, source)?;
            nodes += item.nodes;
            levels = levels.max(item.levels + 1);
            places.insert(text(field, "name").to_owned(), items.len());
            fields.push(text(field, "name").to_owned());
            items.push(item);
            if !rest.is_empty() || nodes > MAX_NODES {
                return Err(Refusal::unreadable(format!(
                    "The user-defined type {keyspace}.{name} is too large for the simulator."
                )));
            }
        }
        Ok(Type {
            shape: Shape::Defined(Arc::new(Defined {
                keyspace,
                name: name.into(),
                fields,
                places,
            })),
            frozen: false,
            items,
            nodes,
            levels,
        })
    }
}
