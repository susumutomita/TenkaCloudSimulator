use alloc::{collections::BTreeMap, string::String, vec::Vec};
use serde::Serialize;

mod evaluate;
mod validate;
pub use evaluate::lower;
pub use validate::{Node, validate};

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

pub const PRINCIPAL_LIMIT: i64 = 1000;
pub fn writable(name: &str) -> Result<(), &'static str> {
    if name == ADMINISTRATOR {
        Err("the simulator administrator is reserved")
    } else {
        Ok(())
    }
}

pub fn requires_existing(count: i64) -> bool {
    count >= PRINCIPAL_LIMIT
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
