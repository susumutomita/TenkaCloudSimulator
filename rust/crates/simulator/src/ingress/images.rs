//! The image registry of Amazon ECR. Its requests name the registry as their
//! host. A layer can have several GiB, so the listener hands in the body part
//! by part and sends the answer in the same way.
use super::{Host, Simulator, error, request_host, validate_development};
use http::{HeaderValue, Request, StatusCode, header};
use rusqlite::Connection;
use std::collections::BTreeMap;
use tenka_sim_aws::sdk::Session;
use tenka_sim_catalog_integration::ecr::registry::{self, Process, Registry};
pub use tenka_sim_catalog_integration::ecr::registry::{Answer, Body, Content, Incomplete, Layer};
use tenka_sim_core::policy::{Identities, Snapshot};
use tenka_sim_rules::aws::ACCOUNT;

pub(super) mod setting;
#[cfg(test)]
mod tests;

enum Caller {
    /// A principal that a request without a login selected.
    Named(String),
    /// A role session behind a password, with the policy of its role.
    Role(Session, Snapshot),
}

struct Served<'a> {
    host: &'a dyn Host,
    caller: Caller,
}
impl Process for Served<'_> {
    fn decide(
        &self,
        db: &Connection,
        action: &str,
        arn: &str,
        tags: &BTreeMap<String, String>,
    ) -> Option<String> {
        let named;
        let (policy, user) = match &self.caller {
            Caller::Named(name) => {
                named = Identities::snapshot_in(db, name).ok()?;
                (&named, None)
            }
            Caller::Role(session, policy) => (policy, Some(session.user_id())),
        };
        let decision = crate::catalog::tagged(policy, action, arn, tags, user);
        Some(decision.as_str().to_owned())
    }
    fn unix_millis(&self) -> i64 {
        self.host.unix_millis()
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        self.host.random(bytes)
    }
    fn log(&self, line: &str) {
        self.host.log(line);
    }
}

impl<H: Host> Simulator<H> {
    /// Whether the public listener serves this host as a registry. It does so
    /// only without a login, because docker cannot send an access token.
    pub fn has_registry(&self, host: &str) -> bool {
        self.access.is_none() && registry::named(host).is_some()
    }

    /// Answer a request on the public listener to a host that `has_registry`.
    pub fn registry(&self, request: &Request<()>, body: &mut dyn Body) -> Answer {
        let answer = match registry::named(request_host(request)) {
            _ if self.access.is_some() => plain(StatusCode::FORBIDDEN, "Forbidden"),
            None => plain(StatusCode::NOT_FOUND, "404 page not found"),
            Some((_, region)) => match validate_development(request) {
                Err(reason) => plain(StatusCode::FORBIDDEN, reason),
                Ok(()) => {
                    let name = Self::development_principal(request.headers());
                    self.serve_registry(Caller::Named(name), &region, request, body)
                }
            },
        };
        Self::response_headers(Self::service_headers(answer), false)
    }

    /// Answer a request from inside a virtual machine. Only the password that
    /// a role session asked for signs it in, with the rights of its role.
    pub fn machine_registry(&self, request: &Request<()>, body: &mut dyn Body) -> Answer {
        let host = request_host(request);
        let caller = registry::named(host)
            .filter(|(account, _)| *account == ACCOUNT)
            .and_then(|(_, region)| {
                let password = request
                    .headers()
                    .get(header::AUTHORIZATION)?
                    .to_str()
                    .ok()?;
                let passwords = self.access.as_ref()?.authority.passwords();
                let db = self._state.lock().ok()?;
                let (session, policy) = passwords.caller(password, &region, &db, &self.host)?;
                Some((Caller::Role(session, policy), region))
            });
        match caller {
            Some((caller, region)) => {
                let answer = self.serve_registry(caller, &region, request, body);
                Self::response_headers(Self::service_headers(answer), false)
            }
            None => {
                let mut answer = registry::sign_in(host);
                let store = HeaderValue::from_static("no-store");
                answer.headers_mut().insert(header::CACHE_CONTROL, store);
                answer
            }
        }
    }

    fn serve_registry(
        &self,
        caller: Caller,
        region: &str,
        request: &Request<()>,
        body: &mut dyn Body,
    ) -> Answer {
        let process = Served {
            host: &self.host,
            caller,
        };
        let registry = Registry {
            state: &self._state,
            process: &process,
            region,
            account: ACCOUNT,
        };
        let serve = std::panic::AssertUnwindSafe(|| registry.serve(request, body));
        std::panic::catch_unwind(serve)
            .unwrap_or_else(|_| plain(StatusCode::INTERNAL_SERVER_ERROR, "Internal Server Error"))
    }
}

fn plain(status: StatusCode, message: &str) -> Answer {
    error(status, message).map(Content::Bytes)
}
