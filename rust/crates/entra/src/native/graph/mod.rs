//! The Microsoft Graph subset of one disposable directory. Its management
//! authority and its access tokens are valid only here. No credentials of
//! Azure or AWS are used.
use super::{Host, Reply, Request, claims};
use sha2::{Digest, Sha256};
use std::{
    collections::{BTreeMap, HashMap},
    sync::{Arc, Mutex, MutexGuard, PoisonError},
    time::Duration,
};
use tenka_sim_rules::entra::permissions::{Permission, Scope};

mod answer;
mod applications;
mod certificates;
mod consent;
mod filter;
mod json;
mod operations;
mod policies;
mod principals;
mod query;
mod saml;
mod settings;
mod store;
mod templates;
mod tenant;
mod token;
mod users;
mod wire;

use answer::{Refusal, UNAVAILABLE};
use applications::App;
use policies::Policy;
pub use saml::{Enterprise, SamlAccess};
use store::Store;

pub const APPLICATION_READ_ALL: &str = Permission::ReadApplications.id();
pub const APPLICATION_READ_WRITE_ALL: &str = Permission::WriteApplications.id();
pub const APP_ROLE_ASSIGNMENT_READ_WRITE_ALL: &str = Permission::AssignRoles.id();
pub const GROUP_READ_WRITE_ALL: &str = Permission::WriteGroups.id();
pub const ORGANIZATION_READ_ALL: &str = Permission::ReadOrganization.id();
pub const POLICY_READ_ALL: &str = Permission::ReadPolicies.id();
pub const POLICY_READ_WRITE_APPLICATION_CONFIGURATION: &str = Permission::WritePolicies.id();
pub const USER_INVITE_ALL: &str = Permission::InviteUsers.id();
pub const USER_READ_ALL: &str = Permission::ReadUsers.id();

/// Resolves the explicit permission that the operator asks for. There is no
/// default permission.
pub fn application_role_id(permission: &str) -> Option<&'static str> {
    [Permission::ReadApplications, Permission::WriteApplications]
        .into_iter()
        .find(|p| p.name() == permission)
        .map(Permission::id)
}

/// The object IDs that exist from the start.
#[derive(Clone, Debug)]
struct Names {
    tenant: String,
    /// The service principal of Graph itself.
    graph: String,
    user: String,
}

/// What an access token stands for.
struct Session {
    application: String,
    scope: Scope,
    /// On the clock of `Host::elapsed`.
    expires: Duration,
}

type Hash = [u8; 32];
type Report = dyn Fn(&str, &str) + Send + Sync;

/// Everything that an operation reads or changes.
struct State {
    host: Host,
    names: Arc<Names>,
    store: Option<Store>,
    policies: BTreeMap<String, Policy>,
    apps: BTreeMap<String, App>,
    sessions: HashMap<Hash, Session>,
    consent: Option<Arc<Report>>,
}

/// One directory behind one TLS listener.
pub struct Directory {
    names: Arc<Names>,
    operator: Hash,
    state: Mutex<State>,
}

impl Directory {
    /// A new directory and the token of its operator.
    pub fn new(host: Host) -> Result<(Arc<Self>, String), String> {
        let (state, operator, hash) = State::new(host)?;
        Ok((Self::from_state(state, hash), operator))
    }

    /// Keeps the registrations from the template and the synthetic user in a
    /// dedicated database. A new owner retires the previous one. Tokens,
    /// passwords, the access of the operator and signing keys are not kept.
    pub fn open(db: rusqlite::Connection, host: Host) -> Result<(Arc<Self>, String), String> {
        let (mut state, operator, hash) = State::new(host)?;
        state.load(db)?;
        Ok((Self::from_state(state, hash), operator))
    }

    fn from_state(state: State, operator: Hash) -> Arc<Self> {
        Arc::new(Self {
            names: state.names.clone(),
            operator,
            state: Mutex::new(state),
        })
    }

    pub fn tenant_id(&self) -> &str {
        &self.names.tenant
    }
    /// The object ID of the service principal of Graph itself.
    pub fn graph_id(&self) -> &str {
        &self.names.graph
    }
    /// The tenant and its synthetic user.
    pub fn subject(&self) -> (String, String) {
        (self.names.tenant.clone(), self.names.user.clone())
    }

    pub fn handle(&self, request: &Request) -> Reply {
        answer::complete(self.answer(request)).send()
    }

    /// Lets an application use a permission that its registration did not ask
    /// for. A real tenant answers 403 until an administrator consents. Here the
    /// directory consents itself when a request needs it, and calls `report`
    /// with the name of the application and of the permission. Without this
    /// call, the directory refuses such requests, too.
    pub fn consent_to(&self, report: Box<Report>) {
        self.lock().consent = Some(report.into());
    }

    /// Every operation leaves the state complete, also after a panic.
    fn lock(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }
}

impl State {
    fn new(host: Host) -> Result<(Self, String, Hash), String> {
        let id = || new_id(&host).map_err(|_| "no random values".to_owned());
        let names = Arc::new(Names {
            tenant: id()?,
            graph: id()?,
            user: id()?,
        });
        let (operator, hash) = credential(&host).map_err(|_| "no random values".to_owned())?;
        let state = Self {
            host,
            names,
            store: None,
            policies: BTreeMap::new(),
            apps: BTreeMap::new(),
            sessions: HashMap::new(),
            consent: None,
        };
        Ok((state, operator, hash))
    }

    /// Whether this process still owns the directory.
    fn current(&self) -> bool {
        self.store
            .as_ref()
            .is_none_or(|store| store.current(&self.names.tenant))
    }
    fn id(&self) -> Result<String, Refusal> {
        new_id(&self.host)
    }
    fn now(&self) -> i128 {
        self.host.unix_nanos()
    }
}

/// A random version 4 UUID in lower case.
fn new_id(host: &Host) -> Result<String, Refusal> {
    let mut b = [0; 16];
    host.random(&mut b).map_err(|_| UNAVAILABLE)?;
    b[6] = b[6] & 15 | 64;
    b[8] = b[8] & 63 | 128;
    let hex = hex(&b);
    let id = [
        &hex[..8],
        &hex[8..12],
        &hex[12..16],
        &hex[16..20],
        &hex[20..],
    ]
    .join("-");
    debug_assert!(claims::canonical(&id));
    Ok(id)
}

/// A random secret and its hash. Only the hash is kept.
fn credential(host: &Host) -> Result<(String, Hash), Refusal> {
    let mut bytes = [0; 32];
    host.random(&mut bytes).map_err(|_| UNAVAILABLE)?;
    let text = hex(&bytes);
    let hash = digest(text.as_bytes());
    Ok((text, hash))
}

fn digest(data: &[u8]) -> Hash {
    Sha256::digest(data).into()
}

fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|byte| format!("{byte:02x}")).collect()
}

#[cfg(test)]
mod tests;
