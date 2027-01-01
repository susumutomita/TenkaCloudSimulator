//! Ordered BSON documents retain duplicate names and exact scalar types.
//! Wire format follows https://bsonspec.org/spec.html.
use super::{Error, Result};
mod number;
mod order;
mod read;
#[cfg(test)]
mod tests;
mod write;
pub use number::{integer, nan};
pub use order::{compare, key};
pub use read::{decode, document, envelope};
pub use write::{encode, encode_limit, reply};

pub type Doc = Vec<(String, B)>;

#[derive(Clone, Debug, PartialEq)]
pub enum B {
    Doc(Doc),
    Array(Vec<B>),
    String(String),
    Int(i32),
    Long(i64),
    Double(f64),
    Bool(bool),
    Null,
    Id([u8; 12]),
    Date(i64),
    Stamp(u64),
    Binary(u8, Vec<u8>),
    Regex(String, String),
    /// Decimal128 in (high, low) order. BSON stores the low word first.
    Decimal(u64, u64),
    Min,
    Max,
    /// Internal index values, never encoded.
    None,
    Empty,
    /// Already encoded document embedded in a response.
    Raw(Vec<u8>),
}

pub fn get<'a>(d: &'a Doc, key: &str) -> &'a B {
    d.iter()
        .find(|(name, _)| name == key)
        .map_or(&B::None, |(_, v)| v)
}

const DEPTH: usize = 200;
fn corrupt() -> Error {
    Error(
        11603,
        "The message is not valid BSON of the types that Amazon DocumentDB supports.".into(),
    )
}
fn overflow() -> Error {
    Error(
        15,
        format!("A document is nested more than {DEPTH} levels deep."),
    )
}

pub fn type_code(name: &str) -> Option<i32> {
    Some(match name {
        "double" => 1,
        "string" => 2,
        "object" => 3,
        "array" => 4,
        "binData" => 5,
        "objectId" => 7,
        "bool" => 8,
        "date" => 9,
        "null" => 10,
        "regex" => 11,
        "int" => 16,
        "timestamp" => 17,
        "long" => 18,
        "decimal" => 19,
        "minKey" => -1,
        "maxKey" => 127,
        _ => return None,
    })
}
fn classify(v: &B) -> (i32, i32) {
    match v {
        B::Min => (-1, 0),
        B::None | B::Empty => (0, 1),
        B::Null => (10, 2),
        B::Double(_) => (1, 3),
        B::Int(_) => (16, 3),
        B::Long(_) => (18, 3),
        B::Decimal(..) => (19, 3),
        B::String(_) => (2, 4),
        B::Doc(_) => (3, 5),
        B::Array(_) => (4, 6),
        B::Binary(..) => (5, 7),
        B::Id(_) => (7, 8),
        B::Bool(_) => (8, 9),
        B::Date(_) => (9, 10),
        B::Stamp(_) => (17, 11),
        B::Regex(..) => (11, 12),
        B::Max | B::Raw(_) => (127, 13),
    }
}
pub fn kind(v: &B) -> i32 {
    classify(v).0
}
pub fn order(v: &B) -> i32 {
    classify(v).1
}
