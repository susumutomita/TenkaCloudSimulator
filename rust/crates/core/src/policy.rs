//! Simulator identity policies. Callers must supply trusted provider context,
//! never values taken directly from client headers.
use serde::Serialize;
use std::fmt;
use tenka_sim_rules::policy::Policy as Validated;
pub use tenka_sim_rules::policy::{ADMINISTRATOR, Decision, PolicyContext};

mod identities;
mod parse;
pub use identities::{Identities, Snapshot};
pub use parse::normalize as normalize_json;
#[cfg(test)]
mod tests;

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
#[serde(transparent)]
pub struct Policy(Validated);

impl std::ops::Deref for Policy {
    type Target = Validated;
    fn deref(&self) -> &Validated {
        &self.0
    }
}

impl Policy {
    pub fn about(&self, action: &str) -> Self {
        Self(self.0.about(action))
    }
    /// The policy with the statements of both.
    #[must_use]
    pub fn with(self, other: Self) -> Self {
        Self(self.0.with(other.0))
    }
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
