//! Local simulator port authentication. Only the issuing authority holds
//! the verifier. An authenticated connection retains a weak issuance marker,
//! with no password, token, access key ID, policy or session.
use super::{Authority, Session, digest_text, verify_scope};
use constant_time_eq::constant_time_eq_32;
use rusqlite::Connection;
use sha2::{Digest, Sha256};
use std::{
    sync::{Arc, Weak},
    time::Duration,
};
use tenka_sim_core::{
    Host,
    policy::{ADMINISTRATOR, Identities, Snapshot},
};
use tenka_sim_rules::aws::REGIONS;
use time::{PrimitiveDateTime, macros::format_description};

#[cfg(test)]
mod tests;

const OPERATOR: &str = "TCSIMOPERATOR";
const MAX_LIFETIME: Duration = Duration::from_secs(15 * 60);
const FUTURE: Duration = Duration::from_secs(5 * 60);

/// The protocol supplies the canonical path and query as received. In
/// particular, neither component is URL-decoded or sorted here.
pub struct Signature<'a> {
    pub access_key_id: &'a str,
    pub session_token: &'a str,
    pub region: &'a str,
    pub service: &'a str,
    pub time: &'a str,
    pub lifetime: Duration,
    pub method: &'a str,
    pub path: &'a str,
    pub query: &'a str,
    pub host: &'a str,
    pub body: &'a [u8],
    pub signature: &'a str,
}

pub struct Proof<'a> {
    pub access_key_id: &'a str,
    pub scope: &'a str,
    pub time: &'a str,
    pub text: &'a [u8],
    pub signature: &'a str,
}

pub(super) struct Binding {
    scram: super::Hmac256,
    password: Option<[u8; 32]>,
    issuance: Arc<()>,
}
impl Binding {
    pub(super) fn new(secret: &[u8]) -> Self {
        Self {
            scram: <super::Hmac256 as hmac::KeyInit>::new_from_slice(secret)
                .expect("arbitrary HMAC key size"),
            password: (!secret.is_empty()).then(|| Sha256::digest(secret).into()),
            issuance: Arc::new(()),
        }
    }
    fn identify(&self, password: Option<&[u8; 32]>) -> Option<Identity> {
        let expected = self.password.as_ref()?;
        if password.is_some_and(|digest| !constant_time_eq_32(expected, digest)) {
            return None;
        }
        Some(Identity(Arc::downgrade(&self.issuance)))
    }
}

#[derive(Clone)]
pub struct Identity(Weak<()>);

fn day<'a>(s: &Signature<'a>, now: i128) -> Option<&'a str> {
    if !REGIONS.contains(&s.region)
        || s.lifetime.is_zero()
        || s.time.len() < 16
        || !s.time.is_ascii()
    {
        return None;
    }
    // Go time.Parse accepts an optional fraction immediately after seconds,
    // even when the layout omits it. Keep the original timestamp for the MAC.
    let (whole, suffix) = s.time.split_at(15);
    let fraction = suffix.strip_suffix('Z')?;
    let nanos = if fraction.is_empty() {
        0
    } else {
        let digits = fraction.strip_prefix(['.', ','])?;
        if digits.is_empty() || !digits.bytes().all(|c| c.is_ascii_digit()) {
            return None;
        }
        let n = digits.len().min(9);
        digits[..n].parse::<i128>().ok()? * 10i128.pow((9 - n) as u32)
    };
    let signed = PrimitiveDateTime::parse(
        whole,
        format_description!("[year][month][day]T[hour][minute][second]"),
    )
    .ok()?
    .assume_utc()
    .unix_timestamp_nanos()
        + nanos;
    let age = now.checked_sub(signed)?;
    if age > s.lifetime.min(MAX_LIFETIME).as_nanos() as i128 || age < -(FUTURE.as_nanos() as i128) {
        return None;
    }
    Some(&s.time[..8])
}

fn decode(text: &str) -> Option<[u8; 32]> {
    if text.len() != 64 || !text.bytes().all(|c| c.is_ascii_hexdigit()) {
        return None;
    }
    let mut bytes = [0; 32];
    for (i, slot) in bytes.iter_mut().enumerate() {
        *slot = u8::from_str_radix(&text[i * 2..i * 2 + 2], 16).ok()?;
    }
    Some(bytes)
}

impl Authority {
    fn port_binding(&self, key: &str, password: Option<&[u8; 32]>, now: i64) -> Option<Identity> {
        if key == OPERATOR {
            return self.2.identify(password);
        }
        let mut sessions = self.1.lock().ok()?;
        let credential = sessions.get(key)?;
        if credential.identity.expires() <= now {
            sessions.remove(key);
            return None;
        }
        credential.binding.identify(password)
    }

    /// Compare a presented local password without returning the stored
    /// verifier. Non-key token sign-in belongs to the access adapter.
    pub fn port_password(
        &self,
        id: &str,
        password: &[u8],
        db: &Connection,
        host: &dyn Host,
    ) -> Option<Identity> {
        let digest = Sha256::digest(password).into();
        let identity = self.port_binding(id, Some(&digest), host.unix_millis())?;
        self.port_live(&identity, db, host)?;
        Some(identity)
    }

    pub fn port_signature(
        &self,
        s: Signature<'_>,
        db: &Connection,
        host: &dyn Host,
    ) -> Option<Identity> {
        let now = host.unix_nanos();
        let millis = i64::try_from(now.div_euclid(1_000_000)).ok()?;
        // Pin the issuance before lookup. If it is replaced between these
        // reads, port_live will reject the old marker after verification.
        let identity = self.port_binding(s.access_key_id, None, millis)?;
        self.signed(&s, now)?;
        self.port_live(&identity, db, host)?;
        Some(identity)
    }

    /// Verify a signature of a query. The answer is the session of its key,
    /// or none for the operator.
    pub(super) fn signed(&self, s: &Signature<'_>, now: i128) -> Option<Option<Session>> {
        let millis = i64::try_from(now.div_euclid(1_000_000)).ok()?;
        let (mac, session) = self.lookup(s.access_key_id, s.session_token, millis)?;
        let date = day(s, now)?;
        let signature = decode(s.signature)?;
        let scope = format!("{date}/{}/{}/aws4_request", s.region, s.service);
        let canonical = format!(
            "{}\n{}\n{}\nhost:{}\n\nhost\n{}",
            s.method,
            s.path,
            s.query,
            s.host,
            digest_text(s.body)
        );
        verify_scope(mac, &scope, s.time, canonical.as_bytes(), &signature)?;
        Some(session)
    }

    /// Verify a text that a protocol lets its clients sign in place of a
    /// request. The protocol reads the time and the scope, and its clients can
    /// leave out the session token.
    pub fn port_proof(
        &self,
        proof: &Proof<'_>,
        db: &Connection,
        host: &dyn Host,
    ) -> Option<Identity> {
        let key = proof.access_key_id;
        let identity = self.port_binding(key, None, host.unix_millis())?;
        let mac = if key == OPERATOR {
            self.0.clone()
        } else {
            self.1.lock().ok()?.get(key)?.mac.clone()
        };
        let signature = decode(proof.signature)?;
        verify_scope(mac, proof.scope, proof.time, proof.text, &signature)?;
        self.port_live(&identity, db, host)?;
        Some(identity)
    }

    /// Call for each operation with its current connection or transaction.
    /// Never hold the sessions mutex while reading the role and its policy.
    pub fn port_live(
        &self,
        identity: &Identity,
        db: &Connection,
        host: &dyn Host,
    ) -> Option<(String, Snapshot)> {
        let issuance = identity.0.upgrade()?;
        if Arc::ptr_eq(&self.2.issuance, &issuance) {
            return Some((
                ADMINISTRATOR.into(),
                Identities::snapshot_in(db, ADMINISTRATOR).ok()?,
            ));
        }
        let current = || {
            let sessions = self.1.lock().ok()?;
            let credential = sessions
                .values()
                .find(|c| Arc::ptr_eq(&c.binding.issuance, &issuance))?;
            (credential.identity.expires() > host.unix_millis())
                .then(|| credential.identity.clone())
        };
        let session = current()?;
        let policy = session.snapshot(db)?;
        current()?;
        Some((session.name().into(), policy))
    }
}
pub mod scram;
