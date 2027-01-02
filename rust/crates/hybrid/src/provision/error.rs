//! Why a template is refused.
use std::{borrow::Cow, error, fmt};

pub type Result<T = (), E = Error> = std::result::Result<T, E>;

/// A part of a public text. A constant becomes a `Word` by itself. A text that the
/// program received needs `Word::received`, which stands out.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Word(Cow<'static, str>);

impl Word {
    pub fn received(text: impl Into<String>) -> Self {
        Self(Cow::Owned(text.into()))
    }
}

impl From<&'static str> for Word {
    fn from(text: &'static str) -> Self {
        Self(Cow::Borrowed(text))
    }
}

/// A failure whose text is public: whoever may read the events of a stack can read
/// it. It names the operation, the field and the kind of error. It holds no value of
/// a request and no text of another service.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Fault {
    operation: Word,
    field: Word,
    kind: Word,
}

/// Describes a failure. `field` can be empty.
pub fn new_fault(
    operation: impl Into<Word>,
    field: impl Into<Word>,
    kind: impl Into<Word>,
) -> Fault {
    Fault {
        operation: operation.into(),
        field: field.into(),
        kind: kind.into(),
    }
}

/// Describes an answer with an unexpected status.
pub fn status_fault(operation: impl Into<Word>, field: impl Into<Word>, status: u16) -> Fault {
    new_fault(operation, field, Word::received(format!("HTTP {status}")))
}

impl fmt::Display for Fault {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{} failed: ", self.operation.0)?;
        if !self.field.0.is_empty() {
            write!(f, "{}: ", self.field.0)?;
        }
        f.write_str(&self.kind.0)
    }
}

impl error::Error for Fault {}

#[derive(Debug)]
pub enum Error {
    /// A key that two parsers could read differently.
    Duplicate,
    /// A template that has no exact JSON form or that this module cannot read. Its
    /// owner may read some of it, such as a `%YAML 1.2` directive, and would then
    /// miss what Tenka does for the stack.
    Unsupported(String),
    /// A template that does not show every resource of its stack.
    Opaque,
    Fault(Fault),
    Text(String),
    /// A failure and where it is, such as the logical ID of a resource.
    Within(String, Box<Error>),
    /// A failure of what a caller gave.
    Other(Box<dyn error::Error + Send + Sync>),
}

impl Error {
    fn root(&self) -> &Self {
        match self {
            Self::Within(_, inner) => inner.root(),
            _ => self,
        }
    }

    pub fn is_duplicate(&self) -> bool {
        matches!(self.root(), Self::Duplicate)
    }

    pub fn is_unsupported(&self) -> bool {
        matches!(self.root(), Self::Unsupported(_))
    }

    pub fn is_opaque(&self) -> bool {
        matches!(self.root(), Self::Opaque)
    }

    /// The part of the failure that may become public.
    pub fn fault(&self) -> Option<&Fault> {
        match self.root() {
            Self::Fault(fault) => Some(fault),
            Self::Other(other) => other.downcast_ref(),
            _ => None,
        }
    }

    pub fn other(error: impl Into<Box<dyn error::Error + Send + Sync>>) -> Self {
        Self::Other(error.into())
    }

    pub(super) fn within(self, place: impl Into<String>) -> Self {
        Self::Within(place.into(), Box::new(self))
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Duplicate => f.write_str("duplicate key in template"),
            Self::Unsupported(what) => write!(
                f,
                "unsupported JSON or YAML in a template that Tenka may prepare: {what}"
            ),
            Self::Opaque => f.write_str("the template has a nested stack or a macro"),
            Self::Fault(fault) => fault.fmt(f),
            Self::Text(text) => f.write_str(text),
            Self::Within(place, inner) => write!(f, "{place}: {inner}"),
            Self::Other(other) => other.fmt(f),
        }
    }
}

impl error::Error for Error {
    fn source(&self) -> Option<&(dyn error::Error + 'static)> {
        match self {
            Self::Fault(fault) => Some(fault),
            Self::Within(_, inner) => Some(inner),
            Self::Other(other) => Some(&**other),
            _ => None,
        }
    }
}

impl From<Fault> for Error {
    fn from(fault: Fault) -> Self {
        Self::Fault(fault)
    }
}

pub(super) fn refuse<T>(text: impl Into<String>) -> Result<T> {
    Err(Error::Text(text.into()))
}
