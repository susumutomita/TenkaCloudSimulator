//! Finds the caller of a request and its operation. The order of the checks
//! decides which refusal a client gets.
use super::{
    Directory, State,
    answer::{ABSENT, Answer, DENIED, INVALID, Outcome, UNAUTHORIZED, UNAVAILABLE, complete},
    digest,
    wire::{Call, FORM, JSON},
};
use crate::Request;
use http::Method;
use openssl::memcmp;
use tenka_sim_rules::entra::{
    directory,
    permissions::{Permission, Scope},
};

/// Who sent a request.
#[derive(Clone, Copy)]
pub(super) enum Caller {
    Operator,
    Client(Scope),
}

impl Caller {
    /// The operator has every permission for an object that it can name.
    pub fn may(self, permission: Permission) -> bool {
        self.client().is_none_or(|scope| scope.has(permission))
    }
    /// The management credential is not a client of lookups and invitations.
    pub fn client(self) -> Option<Scope> {
        match self {
            Self::Operator => None,
            Self::Client(scope) => Some(scope),
        }
    }
}

impl Directory {
    pub(super) fn answer(&self, request: &Request) -> Outcome {
        let mut call = Call::read(request)?;
        let token = call.authorization.strip_prefix(b"Bearer ");
        let hash = digest(token.unwrap_or_default());
        let operator = memcmp::eq(&hash, &self.operator);
        let mut state = self.lock();
        if !state.current() {
            return Err(UNAVAILABLE);
        }
        if call.path == format!("/{}/oauth2/v2.0/token", self.names.tenant) {
            if !call.authorization.is_empty() || !call.is(&Method::POST) || !call.plain(FORM) {
                return Err(INVALID);
            }
            return state.issue_token(call.body);
        }
        let now = state.host.elapsed();
        let client = state
            .sessions
            .get(&hash)
            .filter(|session| now < session.expires)
            .map(|session| (session.application.clone(), session.scope));
        if token.is_none() || !operator && client.is_none() {
            return Err(UNAUTHORIZED);
        }
        call.path = call.path.strip_prefix("/v1.0/").ok_or(ABSENT)?.to_owned();
        match client {
            Some((client, scope)) if !operator => {
                if state.consent.is_some() {
                    Ok(state.with_consent(&call, &client, scope))
                } else {
                    state.operate(&call, Caller::Client(scope))
                }
            }
            _ => state.operate(&call, Caller::Operator),
        }
    }
}

impl State {
    pub(super) fn operate(&mut self, call: &Call, caller: Caller) -> Outcome {
        let path = call.path.as_str();
        if let Some(outcome) = self.policy_operation(call, caller) {
            return outcome;
        }
        if let Some(outcome) = self.group_operation(call, caller) {
            return outcome;
        }
        if call.is(&Method::GET) {
            if !call.body.is_empty() {
                return Err(INVALID);
            }
            return match self.read_tenant(call, caller) {
                Some(outcome) => outcome,
                None => self.read(path, call.query),
            };
        }
        if let Some(outcome) = self.service_operation(call, caller) {
            return outcome;
        }
        // Like a user lookup, an invitation needs a client with its own
        // permission.
        if let Some(scope) = caller.client()
            && path == "invitations"
            && call.is(&Method::POST)
        {
            return self.invite(call, scope);
        }
        if let Some(object) = path.strip_prefix("applications/")
            && call.is(&Method::PATCH)
        {
            write_applications(call, caller)?;
            return self.update_application(object, call.body);
        }
        if path.starts_with("applicationTemplates/")
            && path.ends_with("/instantiate")
            && call.is(&Method::POST)
        {
            write_applications(call, caller)?;
            return self.instantiate(path, call.body);
        }
        // Credentials and Graph permissions still require the operator.
        let deleted = path
            .strip_prefix("applications/")
            .filter(|_| call.is(&Method::DELETE) && call.body.is_empty());
        let permitted = match (caller, deleted) {
            (Caller::Operator, _) => true,
            (_, Some(object)) if caller.may(Permission::WriteApplications) => {
                self.apps.get(object).is_none_or(|app| {
                    directory::client_may_delete(
                        app.role.is_some(),
                        app.password.is_some(),
                        !app.permits.is_empty(),
                    )
                })
            }
            _ => false,
        };
        if !permitted {
            return Err(DENIED);
        }
        if !call.query.is_empty() {
            return Err(INVALID);
        }
        if let Some(object) = deleted {
            return self.delete_application(object);
        }
        if !call.is(&Method::POST) || call.media != JSON {
            return Err(INVALID);
        }
        self.create(path, call.body)
    }

    /// Consents to the fewest permissions with which the directory does not
    /// refuse the request. A refused request has changed nothing, so it can be
    /// repeated.
    fn with_consent(&mut self, call: &Call, client: &str, scope: Scope) -> Answer {
        let serve = |state: &mut Self, scope| -> Answer {
            complete(state.operate(call, Caller::Client(scope)))
        };
        let first = serve(self, scope);
        if first.status != http::StatusCode::FORBIDDEN {
            return first;
        }
        self.consent_until(client, scope, |state, scope| {
            let next = serve(state, scope);
            (next.status != http::StatusCode::FORBIDDEN).then_some(next)
        })
        .unwrap_or(first)
    }
}

/// The checks of every write that a client with the permission for
/// applications can send.
fn write_applications(call: &Call, caller: Caller) -> Result<(), super::Refusal> {
    if !caller.may(Permission::WriteApplications) {
        return Err(DENIED);
    }
    if !call.plain(JSON) {
        return Err(INVALID);
    }
    Ok(())
}
