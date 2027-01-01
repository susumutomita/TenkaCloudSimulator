//! Process-local role sessions. Only the response contains the raw secret.
//! The session keeps a keyed MAC state and a digest of the random token.
use super::{Authority, Hmac256, Verified};
mod role;
#[cfg(test)]
mod tests;
use hmac::KeyInit;
use rusqlite::Connection;
use sha2::{Digest, Sha256};
use tenka_sim_core::{
    Host, id,
    policy::{Decision, Identities, Snapshot},
};
use tenka_sim_rules::sdk::{self, DENIED, QueryError};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(super) struct Credential {
    mac: Hmac256,
    token: [u8; 32],
    pub(super) identity: Session,
    pub(super) binding: super::ports::Binding,
}

#[derive(Clone)]
pub struct Session {
    owner_ref: String,
    name: String,
    generation: String,
    user_id: String,
    arn: String,
    expires: i64,
}

impl Session {
    /// The retained SSM store binds a row to one issuance, even if a caller
    /// uses the same role and session name again. No raw key enters SQLite.
    pub(crate) fn owner_ref(&self) -> &str {
        &self.owner_ref
    }
    pub fn name(&self) -> &str {
        &self.name
    }
    pub fn user_id(&self) -> &str {
        &self.user_id
    }
    pub fn expires(&self) -> i64 {
        self.expires
    }
    pub fn snapshot(&self, db: &Connection) -> Option<Snapshot> {
        self.checked_snapshot(db).ok()
    }

    pub fn checked_snapshot(&self, db: &Connection) -> Result<Snapshot, sdk::s3::Error> {
        use sdk::s3::Error;
        // Bind the ownership/generation and the current policy to one read,
        // including callers outside a service transaction.
        let read = db
            .is_autocommit()
            .then(|| db.unchecked_transaction())
            .transpose()
            .map_err(|_| Error::State)?;
        if self.generation.is_empty() || role::generation(db, &self.name)? != self.generation {
            return Err(Error::Key);
        }
        let snapshot = Identities::snapshot_in(db, &self.name).map_err(|_| Error::State)?;
        if let Some(tx) = read {
            tx.commit().map_err(|_| Error::State)?;
        }
        Ok(snapshot)
    }
}

impl Verified {
    pub fn caller(&self) -> (&str, &str, &str) {
        match &self.session {
            None => (
                "simulator-admin",
                "999999999999",
                "arn:aws:iam::999999999999:root",
            ),
            Some(s) => (&s.user_id, "000000000000", &s.arn),
        }
    }
}

impl Authority {
    pub(super) fn lookup(
        &self,
        key: &str,
        token: &str,
        now: i64,
    ) -> Option<(Hmac256, Option<Session>)> {
        if key == "TCSIMOPERATOR" {
            return token.is_empty().then(|| (self.0.clone(), None));
        }
        let mut sessions = self.1.lock().ok()?;
        let credential = sessions.get(key)?;
        if credential.identity.expires <= now {
            sessions.remove(key);
            return None;
        }
        if !constant_time_eq::constant_time_eq_32(&credential.token, &Sha256::digest(token).into())
        {
            return None;
        }
        Some((credential.mac.clone(), Some(credential.identity.clone())))
    }

    pub fn assume(
        &self,
        caller: &Verified,
        fields: &sdk::Fields,
        db: &mut Connection,
        host: &dyn Host,
    ) -> Result<String, QueryError> {
        let input = sdk::assume(fields)?;
        let tx = db
            .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
            .map_err(|_| DENIED)?;
        let role = role::resolve(&tx, input.role).map_err(|_| DENIED)?;
        if role.name != input.role {
            return Err(DENIED);
        }
        sdk::duration_allowed(input.duration, role.duration, caller.session.is_some())?;
        let (_, account, arn) = caller.caller();
        let name = if let Some(s) = &caller.session {
            let snapshot = s.snapshot(&tx).ok_or(DENIED)?;
            let values = tenka_sim_rules::policy::PolicyContext::from([(
                "aws:userid".into(),
                s.user_id.clone(),
            )]);
            if s.expires <= host.unix_millis()
                || snapshot.decision_known("sts:AssumeRole", &role.arn(), &values, &[])
                    != Decision::Allowed
            {
                return Err(DENIED);
            }
            s.name()
        } else {
            tenka_sim_core::policy::ADMINISTRATOR
        };
        if !role
            .trust_allows(account, name, arn, input.external)
            .map_err(|_| QueryError::invalid("Unsupported or invalid role trust policy."))?
        {
            return Err(DENIED);
        }
        let mut sessions = self.1.lock().map_err(|_| DENIED)?;
        let now = host.unix_millis();
        sessions.retain(|_, c| c.identity.expires > now);
        if sessions.len() >= 1000 {
            return Err(DENIED);
        }
        let expires = now.checked_add(input.duration * 1000).ok_or(DENIED)?;
        let expiry = OffsetDateTime::from_unix_timestamp_nanos(i128::from(expires) * 1_000_000)
            .map_err(|_| DENIED)?
            .format(&Rfc3339)
            .map_err(|_| DENIED)?;
        let key = format!(
            "TCSIMASIA{}",
            id::random_hex::<16>(host).map_err(|_| DENIED)?
        );
        if sessions.contains_key(&key) {
            return Err(DENIED);
        }
        let secret = id::random_hex::<32>(host).map_err(|_| DENIED)?;
        let token = id::random_hex::<32>(host).map_err(|_| DENIED)?;
        let mac =
            Hmac256::new_from_slice(format!("AWS4{secret}").as_bytes()).map_err(|_| DENIED)?;
        let identity = Session {
            owner_ref: super::digest_text(key.as_bytes()),
            user_id: format!("{}:{}", role.id, input.name),
            arn: format!(
                "arn:aws:sts::000000000000:assumed-role/{}/{}",
                role.name, input.name
            ),
            name: role.name,
            generation: role.id,
            expires,
        };
        let xml = format!(
            "<Credentials><AccessKeyId>{key}</AccessKeyId><SecretAccessKey>{secret}</SecretAccessKey><SessionToken>{token}</SessionToken><Expiration>{expiry}</Expiration></Credentials><AssumedRoleUser><AssumedRoleId>{}</AssumedRoleId><Arn>{}</Arn></AssumedRoleUser>",
            identity.user_id, identity.arn
        );
        tx.commit().map_err(|_| DENIED)?;
        sessions.insert(
            key,
            Credential {
                binding: super::ports::Binding::new(secret.as_bytes()),
                mac,
                token: Sha256::digest(token).into(),
                identity,
            },
        );
        Ok(xml)
    }
}
