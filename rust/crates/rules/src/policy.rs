use alloc::{collections::BTreeMap, string::String, vec::Vec};
use serde::Serialize;

mod evaluate;
mod validate;
pub use evaluate::{equal_fold, lower, upper};
pub use validate::{Node, quoted_key, validate};

pub const ADMINISTRATOR: &str = "simulator-admin";
pub type PolicyContext = BTreeMap<String, String>;
type Conditions = BTreeMap<String, BTreeMap<String, Vec<String>>>;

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
/// validate(), and cannot set their own permissions boundary.
#[derive(Clone, Debug, Serialize)]
#[serde(rename_all = "PascalCase")]
pub struct Policy {
    version: String,
    statement: Option<Vec<Statement>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    boundary: Option<Vec<Statement>>,
}

impl Policy {
    /// The denied actions and resources of a document that is not an identity
    /// policy and has its own limits, such as the policy of a resource.
    pub fn denying(statements: Vec<[Vec<String>; 2]>) -> Self {
        let statements = statements.into_iter().map(|[action, resource]| Statement {
            sid: String::new(),
            effect: "Deny".into(),
            action,
            resource,
            condition: Conditions::new(),
        });
        Self {
            version: "2012-10-17".into(),
            statement: Some(statements.collect()),
            boundary: None,
        }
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

impl Policy {
    /// The policy with the statements of both. A denial in either one wins.
    #[must_use]
    pub fn with(mut self, other: Self) -> Self {
        let mut all = self.statement.take().unwrap_or_default();
        all.extend(other.statement.into_iter().flatten());
        self.statement = Some(all);
        self
    }
}

pub const PRINCIPAL_LIMIT: i64 = 1000;

#[derive(Debug, PartialEq, Eq)]
pub enum SaveError {
    Reserved,
    ServiceUnavailable,
    PreconditionFailed,
}

pub fn is_administrator(name: &str) -> bool {
    name == ADMINISTRATOR
}

pub fn writable(name: &str) -> Result<(), SaveError> {
    if is_administrator(name) {
        Err(SaveError::Reserved)
    } else {
        Ok(())
    }
}

pub fn requires_existing(count: i64) -> bool {
    count >= PRINCIPAL_LIMIT
}

/// At capacity only an already allocated principal may be written. For
/// create-only writes the atomic insert still decides whether it conflicts.
pub fn existing_at_capacity(exists: bool) -> Result<(), SaveError> {
    exists.then_some(()).ok_or(SaveError::ServiceUnavailable)
}

pub fn saved(create_only: bool, changed: usize) -> Result<(), SaveError> {
    if create_only && changed == 0 {
        return Err(SaveError::PreconditionFailed);
    }
    Ok(())
}

pub fn decision(
    admin: bool,
    policy: Option<&Policy>,
    action: &str,
    resource: &str,
    context: Option<(&PolicyContext, &[&str])>,
) -> Decision {
    if admin {
        return Decision::Allowed;
    }
    let Some(policy) = policy else {
        return Decision::ImplicitDeny;
    };
    match context {
        Some((values, absent)) => policy.evaluate_known(action, resource, values, absent),
        None => policy.evaluate(action, resource),
    }
}

/// What a request on a resource whose tags are known tells a policy: the
/// values, and the prefixes of the keys that have none.
#[cfg(feature = "aws")]
pub fn tagged(
    action: &str,
    tags: &BTreeMap<String, String>,
    user: Option<&str>,
) -> (PolicyContext, [String; 2]) {
    let service = action.split(':').next().unwrap_or_default();
    let prefixes = ["aws", service].map(|owner| alloc::format!("{owner}:ResourceTag/"));
    let mut values = PolicyContext::new();
    if let Some(user) = user {
        values.insert("aws:userid".into(), user.into());
    }
    for (key, value) in tags {
        for prefix in &prefixes {
            values.insert(alloc::format!("{prefix}{key}"), value.clone());
        }
    }
    (values, prefixes)
}

#[cfg(any(feature = "aws", feature = "gcp"))]
pub use validate::is_printable;
