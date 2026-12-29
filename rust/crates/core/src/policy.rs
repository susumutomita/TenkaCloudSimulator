//! Simulator identity policies. Callers must supply trusted provider context,
//! never values taken directly from client headers.
use serde::Serialize;
use std::{collections::BTreeMap, fmt};

mod evaluate;
mod identities;
mod parse;
pub use identities::{Identities, Snapshot};
#[cfg(test)]
mod tests;

pub const ADMINISTRATOR: &str = "simulator-admin";
pub type PolicyContext = BTreeMap<String, String>;
type Conditions = BTreeMap<String, BTreeMap<String, Vec<String>>>;

#[derive(Debug)]
pub enum Error {
    Invalid(String),
    ServiceUnavailable,
    PreconditionFailed,
    Database(rusqlite::Error),
}

impl From<rusqlite::Error> for Error {
    fn from(e: rusqlite::Error) -> Self {
        Self::Database(e)
    }
}
impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Invalid(s) => f.write_str(s),
            Self::Database(e) => e.fmt(f),
            Self::ServiceUnavailable => f.write_str("Simulator principal limit reached."),
            Self::PreconditionFailed => f.write_str("An identity with this name already exists."),
        }
    }
}
impl std::error::Error for Error {}
type Result<T> = std::result::Result<T, Error>;

#[derive(Clone, Debug, Serialize)]
#[serde(rename_all = "PascalCase")]
struct Statement {
    #[serde(skip_serializing_if = "String::is_empty")]
    sid: String,
    effect: String,
    action: Vec<String>,
    resource: Vec<String>,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    condition: Conditions,
}

/// Only validated statements enter the evaluator. User documents must use
/// parse(), and cannot set their own permissions boundary.
#[derive(Clone, Debug, Serialize)]
#[serde(rename_all = "PascalCase")]
pub struct Policy {
    version: String,
    statement: Option<Vec<Statement>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    boundary: Option<Vec<Statement>>,
}

impl Policy {
    pub fn parse(bytes: &[u8]) -> Result<Self> {
        parse::document(bytes, false)
    }
    pub fn parse_role(bytes: &[u8]) -> Result<Self> {
        parse::document(bytes, true)
    }

    pub fn document(&self) -> Result<String> {
        // Match encoding/json's HTML-safe escaping and line separators.
        let json = serde_json::to_string(self).map_err(|e| Error::Invalid(e.to_string()))?;
        Ok(json
            .replace('&', r"\u0026")
            .replace('<', r"\u003c")
            .replace('>', r"\u003e")
            .replace('\u{2028}', r"\u2028")
            .replace('\u{2029}', r"\u2029"))
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub enum Decision {
    Allowed,
    ImplicitDeny,
    ExplicitDeny,
    BoundaryDeny,
}

impl Decision {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Allowed => "allowed",
            Self::ImplicitDeny => "implicitDeny",
            Self::ExplicitDeny => "explicitDeny",
            Self::BoundaryDeny => "boundaryDeny",
        }
    }
}
