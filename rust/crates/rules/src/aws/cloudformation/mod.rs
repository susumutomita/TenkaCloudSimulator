//! CloudFormation values retain numeric spelling until an operation explicitly
//! accepts a number. Parsing and storage belong to the template adapter.
use alloc::{collections::BTreeMap, string::String, vec::Vec};

pub mod conditions;
pub mod custom;
pub mod declarations;
mod dependencies;
pub mod ecs;
pub mod events;
mod intrinsics;
pub mod origin;
pub mod parameters;
pub mod plan;
pub mod query;
mod resolve;
pub mod s3;
#[cfg(test)]
mod tests;

pub use dependencies::{dependencies, resource_order, walk_references};
pub use intrinsics::{SubPart, gives_list, sub_parts, value_intrinsic_shape};

pub type Result<T> = core::result::Result<T, String>;
pub type Object = BTreeMap<String, Value>;
pub const DEPTH: usize = 32;
pub const NODES: usize = 10_000;
pub const STRING_BYTES: usize = 51_200;
pub const VALUES_BYTES: usize = 4 << 20;
pub const DOCUMENT_BYTES: usize = 16 << 20;
pub const VALUES_LIMIT_ERROR: &str = "the parameters and resolved values of the stack exceed 4 MiB";

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Value {
    Null,
    Bool(bool),
    Number(String),
    String(String),
    Array(Vec<Value>),
    Object(Object),
}

impl Value {
    pub fn object(&self) -> Option<&Object> {
        match self {
            Self::Object(v) => Some(v),
            _ => None,
        }
    }
    pub fn array(&self) -> Option<&[Value]> {
        match self {
            Self::Array(v) => Some(v),
            _ => None,
        }
    }
    pub fn text(&self) -> &str {
        match self {
            Self::String(v) => v,
            _ => "",
        }
    }
    pub fn scalar_text(&self) -> Option<&str> {
        match self {
            Self::Number(v) | Self::String(v) => Some(v),
            _ => None,
        }
    }
}

/// Charge strings at the size reserved by the Go stack budget, including
/// quotes and the conservative six-byte cost for a replacement character.
pub fn text_bytes(value: &str) -> usize {
    2 + value
        .chars()
        .map(|c| match c {
            '"' | '\\' | '\u{8}' | '\u{c}' | '\n' | '\r' | '\t' => 2,
            '\0'..='\u{1f}' | '<' | '>' | '&' | '\u{2028}' | '\u{2029}' | '\u{fffd}' => 6,
            _ => c.len_utf8(),
        })
        .sum::<usize>()
}

#[derive(Debug)]
pub struct Budget(pub usize);
impl Budget {
    pub fn take(&mut self, bytes: usize) -> Result<()> {
        self.0 = self.0.checked_sub(bytes).ok_or(VALUES_LIMIT_ERROR)?;
        Ok(())
    }
    pub fn text(&mut self, value: &str) -> Result<()> {
        self.take(text_bytes(value) + 1)
    }
}

pub struct Values {
    pub refs: BTreeMap<String, String>,
    pub attrs: BTreeMap<String, String>,
    pub budget: Budget,
}

impl Values {
    pub fn new(refs: BTreeMap<String, String>, attrs: BTreeMap<String, String>) -> Self {
        Self {
            refs,
            attrs,
            budget: Budget(VALUES_BYTES),
        }
    }
}
