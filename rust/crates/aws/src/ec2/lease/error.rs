use super::Lease;
use std::{error::Error as StdError, fmt};

pub type Result<T> = std::result::Result<T, Error>;
const INVALID: &str = "guest lease requires reconciliation or has invalid authority/state";
const PENDING: &str = "guest attachment is sealed or requires reconciliation";
const UNKNOWN: &str = "guest lease reconciliation required";

#[derive(Debug)]
pub struct Error {
    label: &'static str,
    source: Option<Box<dyn StdError + Send + Sync>>,
    candidate: Option<Box<Lease>>,
    reconcile: bool,
}
impl Error {
    fn new(label: &'static str) -> Self {
        Self {
            label,
            source: None,
            candidate: None,
            reconcile: false,
        }
    }
    pub(super) fn missing_profile() -> Self {
        Self::new("The instance profile does not exist.")
    }
    pub fn invalid() -> Self {
        Self::new(INVALID)
    }
    pub fn cause(e: impl StdError + Send + Sync + 'static) -> Self {
        Self {
            source: Some(Box::new(e)),
            ..Self::new("")
        }
    }
    pub(in crate::ec2) fn pending() -> Self {
        Self::new(PENDING)
    }
    pub(in crate::ec2) fn pending_with(e: impl StdError + Send + Sync + 'static) -> Self {
        Self {
            source: Some(Box::new(e)),
            ..Self::new(PENDING)
        }
    }
    pub fn is_attachment_pending(&self) -> bool {
        self.label == PENDING
    }
    pub fn is_reconciliation_required(&self) -> bool {
        self.reconcile
    }
    /// Snapshot returned alongside an error. Get is authoritative even
    /// when a failed local write left this candidate in memory.
    pub fn candidate(&self) -> Option<&Lease> {
        self.candidate.as_deref()
    }
    pub(in crate::ec2) fn with(mut self, candidate: &Lease) -> Self {
        self.candidate = Some(Box::new(candidate.clone()));
        self
    }
    pub(super) fn uncertain(mut self, candidate: &Lease) -> Self {
        self.reconcile = true;
        self.with(candidate)
    }
    pub(super) fn unknown(candidate: &Lease) -> Self {
        Self::new("").uncertain(candidate)
    }
}
impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        if self.reconcile {
            f.write_str(UNKNOWN)?;
            if !self.label.is_empty() || self.source.is_some() {
                f.write_str(": ")?;
            }
        }
        if let Some(e) = &self.source {
            if !self.label.is_empty() {
                writeln!(f, "{}", self.label)?;
            }
            e.fmt(f)
        } else {
            f.write_str(self.label)
        }
    }
}
impl StdError for Error {
    fn source(&self) -> Option<&(dyn StdError + 'static)> {
        self.source.as_deref().map(|e| e as _)
    }
}
impl From<rusqlite::Error> for Error {
    fn from(e: rusqlite::Error) -> Self {
        Self::cause(e)
    }
}

impl From<crate::roles::Error> for Error {
    fn from(_: crate::roles::Error) -> Self {
        Self::new("invalid persisted local IAM instance profile state")
    }
}
