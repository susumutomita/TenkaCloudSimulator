//! CloudShell for a single simulator. Only the trusted console adapter can
//! supply a participant identity. Machine preparation and guest transport
//! remain behind injected interfaces.
mod environment;
#[cfg(test)]
use environment::tests::testing;
mod terminal;
pub use environment::{CloudShell, Role};
pub use terminal::Channel;

use serde::Serialize;
use sha2::{Digest, Sha256};
use std::{
    fmt::{self, Write},
    pin::Pin,
    sync::Arc,
};
use tenka_sim_guest::{
    qga::{self, Context},
    session::{self, Driver},
};

pub const CREATING: &str = "CREATING";
pub const RUNNING: &str = "RUNNING";
pub const SUSPENDING: &str = "SUSPENDING";
pub const SUSPENDED: &str = "SUSPENDED";
pub const FAILED: &str = "FAILED";
const PUT: &str = "cloudshell:PutCredentials";
const GET: &str = "cloudshell:GetEnvironmentStatus";

#[derive(Debug)]
pub enum Error {
    Visit,
    Busy,
    NotRunning,
    Denied(String),
    Other(anyhow::Error),
}
impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Busy => f.write_str("CloudShell is open with another role or in another region"),
            Self::NotRunning => f.write_str("CloudShell is not running"),
            Self::Visit => f.write_str("a console sign-in of a participant is required"),
            Self::Denied(message) => f.write_str(message),
            Self::Other(error) => fmt::Display::fmt(error, f),
        }
    }
}
impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        if let Self::Other(e) = self {
            Some(e.as_ref())
        } else {
            None
        }
    }
}
impl From<anyhow::Error> for Error {
    fn from(e: anyhow::Error) -> Self {
        Self::Other(e)
    }
}
impl From<session::Error> for Error {
    fn from(e: session::Error) -> Self {
        Self::Other(e.into())
    }
}
impl From<qga::Error> for Error {
    fn from(e: qga::Error) -> Self {
        Self::Other(e.into())
    }
}

pub type Result<T> = std::result::Result<T, Error>;
pub type Pending<'a, T> = Pin<Box<dyn Future<Output = Result<T>> + Send + 'a>>;
pub type Launch = (Option<Arc<dyn Machine>>, Option<Error>);
pub type Launching<'a> = Pin<Box<dyn Future<Output = Launch> + Send + 'a>>;

/// A partial machine returned with a launch error is still owned. The
/// deadline on ctx bounds startup only. Always return cleanup obligations.
pub trait Machines: Send + Sync {
    fn launch<'a>(&'a self, ctx: &'a Context, region: &'a str, role: Role) -> Launching<'a>;
}
pub trait Machine: Send + Sync {
    fn open<'a>(&'a self, ctx: &'a Context, rows: u16, cols: u16) -> Pending<'a, Arc<Driver>>;
    fn ended(&self) -> &Context;
    /// Success means all owned resources have been joined and removed.
    fn stop<'a>(&'a self, ctx: &'a Context) -> Pending<'a, ()>;
}
#[derive(Clone, Debug, Serialize)]
#[serde(rename_all = "PascalCase")]
pub struct Status {
    pub environment_id: String,
    pub region: String,
    pub status: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub reason: String,
    pub signed_in: bool,
}

/// One current snapshot. Arguments are action, resource and aws:userid.
pub type Policy = Box<dyn Fn(&str, &str, &str) -> bool + Send + Sync>;
/// The simulator's verified participant only. The adapter validates the
/// original caller and current policy on every snapshot. Any opaque local
/// metadata it issues must be bound to that same role and expire with the
/// original session, sign-in or machine, whichever ends first.
pub trait Identity: Send + Sync {
    fn arn(&self) -> &str;
    fn user_id(&self) -> &str;
    fn role(&self) -> &str;
    fn snapshot(&self, ctx: &Context) -> Result<Policy>;
    fn issue(&self, ctx: &Context, signed_in: &Context, machine: &Context) -> Result<String>;
}

#[derive(Clone)]
pub struct Visit {
    identity: Arc<dyn Identity>,
    alive: Arc<Context>,
    region: String,
    id: String,
}
impl Visit {
    pub fn bind(
        ctx: &Context,
        identity: Arc<dyn Identity>,
        region: &str,
        alive: Arc<Context>,
    ) -> Result<Self> {
        if region.is_empty() || identity.user_id().is_empty() || identity.snapshot(ctx).is_err() {
            return Err(Error::Visit);
        }
        let digest = Sha256::new()
            .chain_update(identity.arn())
            .chain_update([0])
            .chain_update(identity.user_id())
            .chain_update([0])
            .chain_update(region)
            .finalize();
        let mut id = String::with_capacity(36);
        for (n, b) in digest[..16].iter().enumerate() {
            if matches!(n, 4 | 6 | 8 | 10) {
                id.push('-');
            }
            write!(id, "{b:02x}").unwrap();
        }
        Ok(Self {
            identity,
            alive,
            region: region.into(),
            id,
        })
    }
    fn authorize(&self, ctx: &Context, actions: &[&str]) -> Result<()> {
        if self.alive.is_cancelled() {
            return Err(Error::Visit);
        }
        let policy = self.identity.snapshot(ctx)?;
        let arn = format!(
            "arn:aws:cloudshell:{}:000000000000:environment/{}",
            self.region, self.id
        );
        for &action in actions {
            let resource = if action == "cloudshell:CreateEnvironment" {
                "*"
            } else {
                &arn
            };
            if !policy(action, resource, self.identity.user_id()) {
                return Err(Error::Denied(format!(
                    "User: {} is not authorized to perform: {action} on resource: {resource}",
                    self.identity.arn()
                )));
            }
        }
        Ok(())
    }
}
