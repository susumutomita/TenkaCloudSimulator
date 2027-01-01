//! Redis catalog access. The host authenticates the supplied identity and
//! authorizes Connect on each resource before entering the owned transaction.
//! No access string or identity is cached here between commands.
use super::access::Access;
use crate::{
    raw::Raw,
    store::{self, Row, read},
};
use rusqlite::Connection;
use std::fmt;

mod document;
#[cfg(test)]
mod tests;

const DEFAULT: &str = "default";
const OPEN: &str = "open-access";
const DENIED: &str = "the user may not use this cache";
pub const INVALID: &str = "invalid username-password pair or user is disabled.";
pub const SESSION_SECS: i64 = 12 * 60 * 60;

#[derive(Debug)]
pub enum Error {
    Rejected,
    User(String),
    Store(store::Error),
}
impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Rejected => f.write_str(INVALID),
            Self::User(message) => f.write_str(message),
            Self::Store(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
                f.write_str("sql: no rows in result set")
            }
            Self::Store(other) => write!(f, "{other}"),
        }
    }
}
impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Store(err) => Some(err),
            _ => None,
        }
    }
}
impl From<store::Error> for Error {
    fn from(err: store::Error) -> Self {
        Self::Store(err)
    }
}

#[derive(Clone, Debug)]
pub struct User {
    pub name: String,
    pub action: &'static str,
    pub resources: Vec<String>,
    /// Only IAM-signed MemoryDB users have the 12-hour session deadline.
    pub iam: bool,
}

/// Resolve the required authentication mode. The host must use the original
/// supplied name for local authentication, even if the Redis name is default.
/// Any failure at this stage returns the same INVALID sign-in refusal.
pub fn lookup(db: &Connection, cache: &Row, name: &str) -> Result<User, Error> {
    match (cache.service.as_str(), cache.kind.as_str()) {
        ("elasticache", "cacheCluster" | "replicationGroup") => Ok(User {
            name: DEFAULT.into(),
            action: "elasticache:Connect",
            resources: vec![cache.arn.clone()],
            iam: false,
        }),
        ("memorydb", "cluster") => {
            let current = read::find_arn(db, "memorydb", &cache.arn)?;
            let cluster = document::cluster(&current)?;
            let iam = cluster.acl != OPEN;
            if iam && cluster.version.starts_with("6.") {
                return Err(Error::Rejected);
            }
            let name = if iam { name } else { DEFAULT };
            let prefix = cache
                .arn
                .strip_suffix(&format!("cluster/{}", cache.name))
                .unwrap_or(&cache.arn);
            Ok(User {
                name: name.into(),
                action: "memorydb:Connect",
                resources: vec![cache.arn.clone(), format!("{prefix}user/{name}")],
                iam,
            })
        }
        _ => Err(Error::Rejected),
    }
}

impl User {
    /// Pass the current owner row from ports::owned on sign-in and again on
    /// each command. A revoked user ends a connection; a store error does not.
    pub fn access(&self, db: &Connection, cache: &Row) -> Result<Access, Error> {
        if self.resources.first() != Some(&cache.arn) {
            return Err(Error::User(DENIED.into()));
        }
        match (self.action, cache.service.as_str(), cache.kind.as_str()) {
            ("elasticache:Connect", "elasticache", "cacheCluster" | "replicationGroup") => {
                return Ok(Access::full());
            }
            ("memorydb:Connect", "memorydb", "cluster") => {}
            _ => return Err(Error::User(DENIED.into())),
        }
        let cluster = document::cluster(cache)?;
        if cluster.acl == OPEN || self.name == DEFAULT {
            return if cluster.acl == OPEN && self.name == DEFAULT {
                Ok(Access::full())
            } else {
                Err(Error::User(DENIED.into()))
            };
        }
        let find = |kind: &str, name: &str| {
            read::find_by(db, "memorydb", &cache.region, kind, "", name, "name")
        };
        let acl = find("acl", cluster.acl)?;
        if !document::member(&acl, &self.name)? {
            return Err(Error::User(DENIED.into()));
        }
        let user = find("user", &self.name)?;
        let rules = match user.document.get("AccessString") {
            Some(Raw::String(s)) => s.as_str(),
            _ => "",
        };
        let access = Access::parse(rules).map_err(|e| Error::User(format!("{DENIED}: {e}")))?;
        if !access.on {
            return Err(Error::User(format!(
                "{DENIED}: its access string does not switch it on"
            )));
        }
        Ok(access)
    }
}
