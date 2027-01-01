//! What container builds need from the AWS Emulator that owns their roles, and
//! from the listeners that the simulator has for it. The part of the simulator
//! that talks to the emulator implements this.
use crate::service::Handler;
use std::{collections::BTreeMap, pin::Pin, sync::Arc, time::Duration};
use time::OffsetDateTime;

pub type Later<'a, T> = Pin<Box<dyn Future<Output = T> + Send + 'a>>;
/// The services that a container reaches, by the name or the address that it
/// calls.
pub type Sites = BTreeMap<String, Arc<dyn Handler>>;

/// Temporary credentials of a role.
#[derive(Clone)]
pub struct Session {
    pub key: String,
    pub secret: String,
    pub token: String,
    pub expires: OffsetDateTime,
}

/// The container registry of one Region.
pub struct Registry {
    /// The host in the URI of a repository, and its port.
    pub name: String,
    pub port: u16,
    /// The registry's name in AWS on the port of HTTPS, or empty.
    pub official: String,
    /// The host that a client on this computer calls, or empty.
    pub local: String,
    /// Passes the requests to the emulator.
    pub service: Arc<dyn Handler>,
}

impl Registry {
    /// Whether a client means this registry by the host.
    pub fn serves(&self, host: &str) -> bool {
        let authority = match self.port {
            443 => self.name.clone(),
            port => format!("{}:{port}", self.name),
        };
        [&authority, &self.official, &self.local]
            .iter()
            .any(|name| !name.is_empty() && host.eq_ignore_ascii_case(name))
    }
}

/// Why a question about the policies of a role has no answer. `undecided` is
/// set if the emulator cannot evaluate them. Anything else may pass.
#[derive(Clone, Debug, PartialEq)]
pub struct Doubt {
    pub reason: String,
    pub undecided: bool,
}

pub trait Routes: Send + Sync {
    /// Whether the trust policy of a role admits a service for the resource
    /// `source` (Go: ServiceRoutes.trusts). The error says why not.
    fn trusts<'a>(
        &'a self,
        role: &'a str,
        service: &'a str,
        source: &'a str,
    ) -> Later<'a, Result<(), String>>;

    /// A session of a role whose trust policy admits the operator. The
    /// simulator's endpoint accepts it from now on (Go: ServiceRoutes.assume).
    fn assume<'a>(
        &'a self,
        region: &'a str,
        role: &'a str,
        name: &'a str,
        lifetime: Duration,
    ) -> Later<'a, Result<Session, String>>;

    /// What refuses an action on a resource to a role, or nothing if the role
    /// may do it (Go: localEmulator.refusal). `session` can be empty.
    fn refusal<'a>(
        &'a self,
        region: &'a str,
        role: &'a str,
        session: &'a str,
        action: &'a str,
        resource: &'a str,
    ) -> Later<'a, Result<Option<String>, Doubt>>;

    /// The registry of a Region with a repository, if the emulator serves `ecr`
    /// (Go: delegated("ecr") and localEmulator.registry).
    fn registry<'a>(&'a self, region: &'a str) -> Later<'a, Result<Option<Registry>, String>>;

    /// Serves the names of the local Entra directory, if there is one. It reads
    /// the address and the CA for each connection (Go: entraDirectory).
    fn entra(&self) -> Option<Arc<dyn Handler>>;

    /// The names that a certificate for the addresses of the account needs, such
    /// as "*.cloudfront.net", and 127.0.0.1. Empty if the simulator serves none of
    /// them (Go: buildZones).
    fn zones(&self) -> Vec<String>;
    /// The distributions that exist now, by name or by address. Nothing if the
    /// emulator does not answer (Go: viewerInventory and site).
    fn distributions(&self) -> Later<'_, Option<Sites>>;
    /// The APIs, the sign-in domains, the documents of the user pools and the
    /// sign-in services (Go: BrowserInventory, buildEntries, buildSignIns).
    fn entries(&self) -> Later<'_, Option<Sites>>;

    /// Tell the operator how far a build is (Go: ServiceRoutes.progress). `name`
    /// is the same for every call about one build, and `done` is set once.
    fn progress(&self, name: &str, text: &str, done: bool);
}
