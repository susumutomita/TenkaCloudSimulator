//! Connections that outlive the request that opened them. Their credential is
//! checked again for everything that they do.
use super::{ADMIN, Access, Bearer, Input, Principal, Reply, handoff, internal};
use crate::schema::Database;
use rusqlite::Connection;
use std::sync::Mutex;
use tenka_sim_aws::sdk::{Session, presigned};
use tenka_sim_catalog_network::mqtt::End;
use tenka_sim_core::{
    Host,
    policy::{Identities, Snapshot},
};

/// What keeps a connection open.
pub(crate) enum Credential {
    /// The key of the operator, or a simulator without authentication.
    Operator,
    Role(Session),
    /// An access token or a browser session, and whom it signed in.
    Access(Bearer, String),
}

impl Access {
    /// Admit the presigned URL of an MQTT connection.
    pub(super) fn admit_mqtt(
        &self,
        host: &dyn Host,
        request: &mut Input,
        state: &Mutex<Database>,
    ) -> Result<Principal, Reply> {
        let token = request.headers().get("x-simulator-token");
        let mixed = token.is_some_and(|t| !t.is_empty()) || self.browser_key(request).is_some();
        let signer = Some(())
            .filter(|()| !mixed)
            .and_then(|()| self.authority.verify_mqtt(request, host))
            .ok_or_else(|| handoff::sdk_error(request))?;
        let name = match signer {
            None => ADMIN.to_owned(),
            Some(session) => {
                let db = state.lock().map_err(|_| internal())?;
                if session.snapshot(&db).is_none() || session.expires() <= host.unix_millis() {
                    return Err(handoff::sdk_error(request));
                }
                let name = session.name().to_owned();
                request.extensions_mut().insert(session);
                name
            }
        };
        Ok(Principal {
            authenticated: name.clone(),
            selected: name,
            console_scope: None,
        })
    }

    /// The credential of an admitted request.
    pub(crate) fn credential_of(&self, request: &Input, actor: &Principal) -> Option<Credential> {
        if let Some(session) = request.extensions().get::<Session>() {
            return Some(Credential::Role(session.clone()));
        }
        if presigned(request) {
            return Some(Credential::Operator);
        }
        let bearer = self.bearer(request)?;
        Some(Credential::Access(bearer, actor.authenticated.clone()))
    }

    /// Whether an access token or a browser still signs in the same identity.
    fn holds(&self, bearer: &Bearer, name: &str, now: i64) -> bool {
        self.sessions
            .lock()
            .is_ok_and(|mut state| self.name(&mut state, bearer, now).as_deref() == Some(name))
    }
}

impl Credential {
    /// Whether the credential still signs in the same identity. Ask it before
    /// the database is locked: a sign-in reads the database under its own lock.
    pub fn is_valid(&self, access: Option<&Access>, now: i64) -> bool {
        match self {
            Self::Operator => true,
            Self::Role(session) => session.expires() > now,
            Self::Access(bearer, name) => {
                access.is_some_and(|access| access.holds(bearer, name, now))
            }
        }
    }

    /// The policy of the identity as it is now.
    pub fn policy(&self, db: &Connection, principal: &str) -> Result<Snapshot, End> {
        match self {
            Self::Role(session) => session.snapshot(db).ok_or(End::CREDENTIALS),
            _ => Identities::snapshot_in(db, principal).map_err(|_| End::STATE),
        }
    }
}
