//! Passwords of the image registry. One stands for the role session that asked
//! for it and outlives that session, because a machine renews its credentials
//! before a Docker password expires. Keep only the binding to the role, never
//! the secret of the session or of the password.
#[cfg(test)]
mod tests;
use super::{Authority, Session, Verified};
use base64::{Engine, engine::general_purpose::STANDARD};
use rusqlite::Connection;
use sha2::{Digest, Sha256};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex},
};
use tenka_sim_core::{Host, id, policy::Snapshot};
use tenka_sim_rules::aws::ecr as rules;

type Key = [u8; 32];
/// The passwords of one running Simulator. The public selector indexes the
/// grants. The secret has 256 random bits, so its digest needs no stretching.
#[derive(Clone, Default)]
pub struct Passwords(Arc<Mutex<BTreeMap<String, Grant>>>);

struct Grant {
    secret: Key,
    region: String,
    /// None for the operator, whose password no registry accepts.
    session: Option<Session>,
    expires: i64,
}

impl Authority {
    pub fn passwords(&self) -> &Passwords {
        &self.4
    }
}

impl Passwords {
    /// A password of the registry of the Region for a signed request, and the
    /// second at which it expires.
    pub fn issue(&self, caller: &Verified, region: &str, host: &dyn Host) -> Option<(String, i64)> {
        const { assert!(rules::SELECTOR == 2 * 16 && rules::SECRET == 2 * 32) }
        let selector = id::random_hex::<16>(host).ok()?;
        let secret = id::random_hex::<32>(host).ok()?;
        let now = host.unix_millis();
        if caller.role().is_some_and(|role| role.expires <= now) {
            return None;
        }
        let mut grants = self.0.lock().ok()?;
        grants.retain(|_, grant| grant.expires > now);
        if grants.len() >= rules::PASSWORDS || grants.contains_key(&selector) {
            return None;
        }
        let expires = rules::password_expires(now);
        let session = caller.role().map(|role| Session {
            expires,
            ..role.clone()
        });
        let password = format!("{selector}{secret}");
        let grant = Grant {
            secret: Sha256::digest(secret).into(),
            region: region.into(),
            session,
            expires,
        };
        grants.insert(selector, grant);
        Some((password, expires / 1000))
    }

    /// The role session behind the password of a request, with the policy that
    /// its role has now. A role that was deleted or replaced signs nobody in.
    pub fn caller(
        &self,
        authorization: &str,
        region: &str,
        db: &Connection,
        host: &dyn Host,
    ) -> Option<(Session, Snapshot)> {
        let (scheme, encoded) = authorization.split_once(' ')?;
        if !scheme.eq_ignore_ascii_case("basic") {
            return None;
        }
        let text = String::from_utf8(STANDARD.decode(encoded).ok()?).ok()?;
        let (user, password) = text.split_once(':')?;
        if user != "AWS" || password.len() != rules::SELECTOR + rules::SECRET {
            return None;
        }
        let (selector, secret) = password.split_at_checked(rules::SELECTOR)?;
        let session = {
            let grants = self.0.lock().ok()?;
            let grant = grants.get(selector)?;
            let known: Key = Sha256::digest(secret).into();
            if !constant_time_eq::constant_time_eq_32(&grant.secret, &known)
                || grant.region != region
                || grant.expires <= host.unix_millis()
            {
                return None;
            }
            grant.session.clone()?
        };
        let policy = session.snapshot(db)?;
        (session.expires > host.unix_millis()).then_some((session, policy))
    }
}
