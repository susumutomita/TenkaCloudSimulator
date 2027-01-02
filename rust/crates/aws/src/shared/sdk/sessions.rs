//! Process-local role sessions. Only the response contains the raw secret.
//! The session keeps a keyed MAC state and a digest of the random token.
use super::{Authority, Hmac256, Verified};
use crate::roles::Role;
pub mod registry;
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
    pub(super) mac: Hmac256,
    token: [u8; 32],
    pub(super) identity: Session,
    pub(super) binding: super::ports::Binding,
}

/// Whether credentials that somebody lent still count.
pub type Alive = std::sync::Arc<dyn Fn() -> bool + Send + Sync>;

#[derive(Clone)]
pub struct Session {
    pub(super) alive: Option<Alive>,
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
    pub fn arn(&self) -> &str {
        &self.arn
    }
    fn over(&self, now: i64) -> bool {
        self.expires <= now || self.alive.as_ref().is_some_and(|alive| !alive())
    }
    pub fn expires(&self) -> i64 {
        self.expires
    }
    #[cfg(test)]
    pub(crate) fn fixture(db: &Connection, role: &str, name: &str, expires: i64) -> Self {
        let role = role::resolve(db, role).unwrap();
        Self {
            alive: None,
            owner_ref: format!("{}:{name}", role.id),
            user_id: format!("{}:{name}", role.id),
            arn: assumed(&role, name),
            name: role.name.clone(),
            generation: role.id,
            expires,
        }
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
        if self.alive.as_ref().is_some_and(|alive| !alive())
            || self.generation.is_empty()
            || role::generation(db, &self.name)? != self.generation
        {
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
        if credential.identity.over(now) {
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
        tx.commit().map_err(|_| DENIED)?;
        let issued = self
            .issue(&role, input.name, input.duration, host)
            .ok_or(DENIED)?;
        let expiry = issued.expires.format(&Rfc3339).map_err(|_| DENIED)?;
        Ok(format!(
            "<Credentials><AccessKeyId>{}</AccessKeyId><SecretAccessKey>{}</SecretAccessKey><SessionToken>{}</SessionToken><Expiration>{expiry}</Expiration></Credentials><AssumedRoleUser><AssumedRoleId>{}:{}</AssumedRoleId><Arn>{}</Arn></AssumedRoleUser>",
            issued.key,
            issued.secret,
            issued.token,
            role.id,
            input.name,
            assumed(&role, input.name)
        ))
    }

    /// The caller checked that the role trusts who asks.
    pub(super) fn issue(
        &self,
        role: &Role,
        session: &str,
        duration: i64,
        host: &dyn Host,
    ) -> Option<Issued> {
        let expires = host
            .unix_millis()
            .checked_add(duration.checked_mul(1000)?)?;
        let identity = Session {
            alive: None,
            owner_ref: String::new(),
            user_id: format!("{}:{session}", role.id),
            arn: assumed(role, session),
            name: role.name.clone(),
            generation: role.id.clone(),
            expires,
        };
        self.keep(identity, host)
    }

    /// Makes credentials for the session.
    pub(super) fn keep(&self, mut identity: Session, host: &dyn Host) -> Option<Issued> {
        let mut sessions = self.1.lock().ok()?;
        let (now, expires) = (host.unix_millis(), identity.expires);
        sessions.retain(|_, c| !c.identity.over(now));
        if sessions.len() >= 1000 || identity.over(now) {
            return None;
        }
        let key = format!("TCSIMASIA{}", id::random_hex::<16>(host).ok()?);
        if sessions.contains_key(&key) {
            return None;
        }
        let secret = id::random_hex::<32>(host).ok()?;
        let token = id::random_hex::<32>(host).ok()?;
        identity.owner_ref = super::digest_text(key.as_bytes());
        sessions.insert(
            key.clone(),
            Credential {
                binding: super::ports::Binding::new(secret.as_bytes()),
                mac: Hmac256::new_from_slice(format!("AWS4{secret}").as_bytes()).ok()?,
                token: Sha256::digest(&token).into(),
                identity,
            },
        );
        Some(Issued {
            key,
            secret,
            token,
            expires: OffsetDateTime::from_unix_timestamp_nanos(i128::from(expires) * 1_000_000)
                .ok()?,
        })
    }
}

/// What the holder of new credentials gets, once.
pub(super) struct Issued {
    pub(super) key: String,
    pub(super) secret: String,
    pub(super) token: String,
    pub(super) expires: OffsetDateTime,
}

fn assumed(role: &Role, session: &str) -> String {
    format!(
        "arn:aws:sts::000000000000:assumed-role/{}/{session}",
        role.name
    )
}

mod role {
    //! STS also recognizes stacks that store an inline identity policy without
    //! creating an IAM role row. Neither IAM GetRole nor service roles use this path.
    use crate::{
        cloudformation::records::Record,
        roles::{self, Role},
        shared::wire::encode,
    };
    use rusqlite::{Connection, OptionalExtension};
    use serde_json::Value;
    use tenka_sim_rules::sdk::s3::Error;

    fn duration(value: &Value) -> Option<i64> {
        let seconds = match value {
            Value::String(s) => {
                let n = s.parse::<i64>().ok()?;
                if n.to_string() != *s {
                    return None;
                }
                n
            }
            Value::Number(n) => {
                let n = n.as_f64()?;
                if n.fract() != 0.0 {
                    return None;
                }
                n as i64
            }
            _ => return None,
        };
        (3600..=43200).contains(&seconds).then_some(seconds)
    }

    /// The caller holds the read transaction. A native role, including its
    /// tombstone, always takes precedence over a stack with the same name.
    pub(super) fn resolve(db: &Connection, name: &str) -> Result<Role, Error> {
        let owned: bool = db
            .query_row(
                "SELECT EXISTS(SELECT 1 FROM aws_iam_roles WHERE name=?)",
                [name],
                |r| r.get(0),
            )
            .map_err(|_| Error::State)?;
        if owned {
            return roles::get(db, name).map_err(|e| {
                if e.code == "NoSuchEntity" {
                    Error::Key
                } else {
                    Error::State
                }
            });
        }
        let (stack, index, id) = stack_role(db, name)?;
        let role = &stack.resources[index];
        let limit = match role.properties.get("MaxSessionDuration") {
            None => 3600,
            Some(value) => duration(value).ok_or(Error::State)?,
        };
        Ok(Role {
            name: name.into(),
            id,
            trust: encode(&role.properties["AssumeRolePolicyDocument"]),
            duration: limit,
            created: stack.created,
            description: String::new(),
            boundary: String::new(),
        })
    }

    /// Existing sessions follow the current policy of the original generation.
    /// Session duration and trust apply only when issuing credentials.
    pub(super) fn generation(db: &Connection, name: &str) -> Result<String, Error> {
        let native: Option<(String, String, i64)> = db
            .query_row(
                "SELECT name,role_id,deleted FROM aws_iam_roles WHERE name=?",
                [name],
                |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
            )
            .optional()
            .map_err(|_| Error::State)?;
        match native {
            Some((stored, id, 0)) if name == stored => Ok(id),
            Some(_) => Err(Error::Key),
            None => stack_role(db, name).map(|(_, _, id)| id),
        }
    }

    fn stack_role(db: &Connection, name: &str) -> Result<(Record, usize, String), Error> {
        let (raw, id): (String, String) = db
            .query_row(
                "SELECT s.document,s.id FROM aws_cfn_stacks s
 JOIN aws_cfn_ownership o ON o.stack_id=s.id
 JOIN identity_policies i ON i.name=o.physical_id
 WHERE o.kind='AWS::IAM::Role' AND o.physical_id=?",
                [name],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )
            .optional()
            .map_err(|_| Error::State)?
            .ok_or(Error::Key)?;
        let stack: Record = serde_json::from_str(&raw).map_err(|_| Error::State)?;
        if stack.id != id {
            return Err(Error::Key);
        }
        let index = stack
            .resources
            .iter()
            .position(|r| r.kind == "AWS::IAM::Role" && r.physical_id == name)
            .ok_or(Error::Key)?;
        let digest = crate::sdk::digest_text(
            format!("{id}\0{}", stack.resources[index].logical_id).as_bytes(),
        );
        Ok((
            stack,
            index,
            format!("AROA{}", digest[..16].to_ascii_uppercase()),
        ))
    }
}
