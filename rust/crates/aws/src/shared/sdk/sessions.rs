//! Process-local role sessions. Only the response contains the raw secret.
//! The session keeps a keyed MAC state and a digest of the random token.
use super::{Authority, Hmac256, Verified};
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
    identity: Session,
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
                mac,
                token: Sha256::digest(token).into(),
                identity,
            },
        );
        Ok(xml)
    }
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

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    use std::time::Duration;
    use tenka_sim_core::Task;

    struct Fixture;
    impl Host for Fixture {
        fn unix_millis(&self) -> i64 {
            1000
        }
        fn random(&self, buf: &mut [u8]) -> Result<(), String> {
            buf.fill(3);
            Ok(())
        }
        fn elapsed(&self) -> Duration {
            Duration::ZERO
        }
        fn sleep(&self, _: Duration) -> Task {
            panic!()
        }
        fn spawn(&self, _: Task) {
            panic!()
        }
        fn log(&self, _: &str) {}
    }

    const PARAM: &str = "arn:aws:ssm:ap-northeast-1:000000000000:parameter/team/hello";
    fn stack() -> Connection {
        let db = crate::schema::test_db().unwrap();
        let record = json!({"ID":"stack1","Resources":[{"LogicalID":"Viewer","PhysicalID":"TeamViewer","Type":"AWS::IAM::Role","Properties":{
        "MaxSessionDuration":3600,
        "AssumeRolePolicyDocument":{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::999999999999:root"},"Action":"sts:AssumeRole","Condition":{"StringEquals":{"sts:ExternalId":"job-id"}}}]}
        }}]});
        let policy = json!({"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ssm:GetParameter","Resource":PARAM}]});
        db.execute(
            "INSERT INTO aws_cfn_stacks VALUES ('ap-northeast-1','Demo','stack1',?)",
            [record.to_string()],
        )
        .unwrap();
        db.execute(
            "INSERT INTO aws_cfn_ownership VALUES ('','AWS::IAM::Role','TeamViewer','stack1')",
            [],
        )
        .unwrap();
        db.execute(
            "INSERT INTO identity_policies VALUES ('TeamViewer',?)",
            [policy.to_string()],
        )
        .unwrap();
        db
    }

    #[test]
    fn stack_role_session_ends_with_its_owner() {
        let mut db = stack();
        let authority = Authority::new("fixture");
        let caller = Verified {
            service: sdk::Service::Sts,
            session: None,
            s3_signed_millis: None,
        };
        let mut input = sdk::Fields::from([
            (
                "RoleArn".into(),
                "arn:aws:iam::000000000000:role/TeamViewer".into(),
            ),
            ("RoleSessionName".into(), "team-east".into()),
        ]);
        input.insert("ExternalId".into(), "job-id".into());
        input.insert("DurationSeconds".into(), "3600".into());
        authority
            .assume(&caller, &input, &mut db, &Fixture)
            .unwrap();
        let role = authority
            .1
            .lock()
            .unwrap()
            .values()
            .next()
            .unwrap()
            .identity
            .clone();
        assert_eq!(role.user_id(), "AROADD1C39C045F0849C:team-east");
        let policy = role.snapshot(&db).unwrap();
        assert_eq!(
            policy.decision("ssm:GetParameter", PARAM),
            Decision::Allowed
        );
        db.execute("DELETE FROM aws_cfn_ownership WHERE stack_id='stack1'", [])
            .unwrap();
        assert!(role.snapshot(&db).is_none());
        db.execute("DELETE FROM aws_cfn_stacks WHERE id='stack1'", [])
            .unwrap();
        assert!(role.snapshot(&db).is_none());
    }

    #[test]
    fn kms_describe_requires_native_role_and_distinguishes_store_outage() {
        let mut db = stack();
        let authority = Authority::new("fixture");
        let caller = Verified {
            service: sdk::Service::Sts,
            session: None,
            s3_signed_millis: None,
        };
        let fields = sdk::Fields::from([
            (
                "RoleArn".into(),
                "arn:aws:iam::000000000000:role/TeamViewer".into(),
            ),
            ("RoleSessionName".into(), "team-east".into()),
            ("ExternalId".into(), "job-id".into()),
        ]);
        authority
            .assume(&caller, &fields, &mut db, &Fixture)
            .unwrap();
        let role = authority
            .1
            .lock()
            .unwrap()
            .values()
            .next()
            .unwrap()
            .identity
            .clone();
        let policy = json!({"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"kms:DescribeKey","Resource":"*"}]});
        db.execute(
            "UPDATE identity_policies SET document=? WHERE name='TeamViewer'",
            [policy.to_string()],
        )
        .unwrap();
        let mut request = http::Request::post("/")
            .header("content-type", "application/x-amz-json-1.1")
            .header("x-amz-target", "TrentService.DescribeKey")
            .body(br#"{"KeyId":"11111111-1111-4111-8111-111111111111"}"#.to_vec())
            .unwrap();
        request.extensions_mut().insert(role.clone());
        request.extensions_mut().insert(Verified {
            service: sdk::Service::Kms,
            session: Some(role.clone()),
            s3_signed_millis: None,
        });
        let describe =
            |db: &mut Connection| crate::kms::handle(db, &Fixture, role.name(), &request);
        let denied = describe(&mut db);
        assert_eq!(denied.status(), 403);
        assert_eq!(
            denied.headers()["x-amzn-errortype"],
            "AccessDeniedException"
        );
        db.execute(
            "INSERT INTO aws_iam_roles VALUES('TeamViewer',?,'{}','2025-01-01T00:00:00Z','',3600,0)",
            [&role.generation],
        )
        .unwrap();
        assert_eq!(
            describe(&mut db).headers()["x-amzn-errortype"],
            "NotFoundException"
        );
        db.execute("ALTER TABLE aws_iam_roles RENAME TO unavailable_roles", [])
            .unwrap();
        let outage = describe(&mut db);
        assert_eq!(outage.status(), 500);
        assert_eq!(outage.headers()["x-amzn-errortype"], "KMSInternalException");
    }
}
