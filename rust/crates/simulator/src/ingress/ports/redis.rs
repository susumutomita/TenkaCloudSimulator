//! Validate the issuing identity and its current Connect grants on every
//! command. The owned transaction additionally checks the cache generation.
use super::{Host, PortIdentity, Proof, Simulator, ports, store};
use crate::policy::{Identities, Snapshot};
use rusqlite::Connection;
use tenka_sim_aws_catalog::{
    elasticache::lifecycle,
    redis::{
        access::Access,
        login::{self, User},
        resp::Reply,
        session::Refusal,
        store::{self as data, Tx, Watches},
    },
    store::Row,
};
mod iam;
const MEMORY: &str = "Amazon MemoryDB";
const TITLE: &str = "Amazon ElastiCache";
const ACTION: &str = "elasticache:Connect";
const INACTIVE: &str = "NOAUTH The credentials of the connection are no longer valid.";
#[derive(Clone, Debug)]
pub struct Endpoint {
    pub id: String,
    pub mode: String,
    pub view: ports::Open,
    pub owner: Row,
    pub engine: String,
    pub version: String,
    pub cluster: bool,
}
impl From<lifecycle::Endpoint> for Endpoint {
    fn from(endpoint: lifecycle::Endpoint) -> Self {
        let lifecycle::Endpoint {
            row,
            engine,
            version,
            cluster,
            secure,
        } = endpoint;
        let id = lifecycle::port_id(&row);
        let (service, action) = if row.service == "memorydb" {
            (MEMORY, "memorydb:Connect")
        } else {
            (TITLE, ACTION)
        };
        Self {
            mode: format!("{engine} {version} cluster={cluster}"),
            view: ports::Open {
                id: id.clone(),
                service: service.into(),
                region: row.region.clone(),
                resource: row.arn.clone(),
                protocol: "redis".into(),
                action: action.into(),
                number: 0,
                secure,
            },
            id,
            owner: row,
            engine,
            version,
            cluster,
        }
    }
}
/// ElastiCache endpoints use local simulator credentials. Their issuing authority checks expiry on every command.
pub struct Login {
    user: User,
    identity: PortIdentity,
    owner_seq: i64,
}
impl Login {
    pub fn name(&self) -> &str {
        &self.user.name
    }
    pub fn expired(&self, elapsed: std::time::Duration) -> bool {
        self.user.iam && elapsed > std::time::Duration::from_secs(login::SESSION_SECS as u64)
    }
}
fn failure(end: bool, message: impl Into<String>) -> Refusal {
    Refusal {
        end,
        message: message.into(),
    }
}
fn storage() -> Refusal {
    failure(false, data::Error::Stored.reply())
}
fn wrong() -> String {
    format!("WRONGPASS {}", login::INVALID)
}
impl<H: Host> Simulator<H> {
    pub fn redis_targets(&self, service: &str) -> (String, Option<Vec<Endpoint>>) {
        let title = match service {
            "elasticache" => TITLE,
            "memorydb" => MEMORY,
            _ => return (service.into(), None),
        };
        let targets = || {
            self.port_access()?;
            let db = self._state.lock().ok()?;
            let endpoints = if service == "elasticache" {
                lifecycle::targets(&db)
            } else {
                tenka_sim_aws_catalog::memorydb::targets(&db)
            };
            Some(endpoints.ok()?.into_iter().map(Endpoint::from).collect())
        };
        (title.into(), targets())
    }
    // Keep the snapshot from the issuing authority, including role session restrictions.
    pub(super) fn redis_policy(&self, db: &Connection, id: &PortIdentity) -> Option<Snapshot> {
        let access = self.port_access()?;
        match &id.0 {
            Proof::Token(key, expected) => {
                let principal = access.port_user(*key, self.host.unix_millis())?;
                if principal != *expected {
                    return None;
                }
                Identities::snapshot_in(db, &principal).ok()
            }
            Proof::Sdk(identity) => access
                .authority
                .port_live(identity, db, &self.host)
                .map(|(_, policy)| policy),
        }
    }
    fn redis_authorize(&self, db: &Connection, login: &Login) -> Result<(), String> {
        let policy = self
            .redis_policy(db, &login.identity)
            .ok_or_else(|| INACTIVE.to_owned())?;
        for resource in &login.user.resources {
            let action = login.user.action;
            if policy.decision(action, resource).as_str() != "allowed" {
                return Err(format!("NOPERM The identity needs {action} on {resource}"));
            }
        }
        Ok(())
    }
    pub fn redis_login<T>(
        &self,
        endpoint: &Endpoint,
        user: &[u8],
        password: &[u8],
        clock: impl FnOnce() -> T,
        begin: impl FnOnce(),
    ) -> Result<(Login, T), String> {
        let admitted = {
            let db = self._state.lock().map_err(|_| wrong())?;
            login::lookup(
                &db,
                &endpoint.owner,
                std::str::from_utf8(user).unwrap_or_default(),
            )
            .map_err(|_| wrong())?
        };
        let identity = if admitted.iam {
            let name = std::str::from_utf8(user).map_err(|_| wrong())?;
            iam::authenticate(&endpoint.owner, name, password, |signature| {
                self.port_signed(signature)
            })
        } else if user.starts_with(b"TCSIM") {
            self.port_password(std::str::from_utf8(user).map_err(|_| wrong())?, password)
        } else {
            self.port_token(password)
        }
        .ok_or_else(wrong)?;
        // Waiting for the owner lock must not extend the IAM connection.
        let started = clock();
        let db = self._state.lock().map_err(|_| wrong())?;
        let user = admitted;
        let login = Login {
            identity,
            user,
            owner_seq: endpoint.owner.seq,
        };
        self.redis_authorize(&db, &login)?;
        ports::owned(&db, &endpoint.owner, |tx, current| {
            begin();
            Ok(login.user.access(tx, &current).map(|_| ()))
        })
        .map_err(|e| format!("WRONGPASS {e}"))?
        .map_err(|e| format!("WRONGPASS {e}"))?;
        Ok((login, started))
    }
    #[expect(
        clippy::too_many_arguments,
        reason = "The CLI supplies the transaction deadline and command as separate callbacks."
    )]
    pub fn redis_transaction(
        &self,
        endpoint: &Endpoint,
        login: &Login,
        db: i64,
        watches: &Watches,
        begin: impl FnOnce(),
        spent: impl Fn() -> bool,
        run: impl FnOnce(&mut Tx<'_>, &Access) -> Reply,
    ) -> Result<Reply, Refusal> {
        let connection = self._state.lock().map_err(|_| storage())?;
        self.redis_authorize(&connection, login)
            .map_err(|message| failure(true, message))?;
        if login.owner_seq != endpoint.owner.seq
            || login.user.resources.first() != Some(&endpoint.owner.arn)
        {
            return Err(failure(true, format!("NOAUTH {}", ports::Error::Gone)));
        }
        // Latch the wire refusal separately so every failure reaches owned as Err and rolls back the transaction.
        let mut refusal = None;
        let answer = ports::owned(&connection, &endpoint.owner, |sql, current| {
            begin();
            let access = match login.user.access(sql, &current) {
                Ok(access) => access,
                Err(login::Error::Store(error)) => return Err(error.into()),
                Err(error) => {
                    refusal = Some(failure(true, format!("NOAUTH {error}")));
                    return Err(ports::Error::Gone);
                }
            };
            let mut tx = Tx::new(
                sql,
                current.seq,
                db,
                self.host.unix_millis(),
                &spent,
                watches,
            );
            let reply = run(&mut tx, &access);
            if let Err(e) = tx.tell() {
                refusal = Some(failure(false, e.reply()));
                return Err(store::Error::Invalid(e.reply()).into());
            }
            Ok(reply)
        });
        answer.map_err(|error| {
            refusal.unwrap_or_else(|| match error {
                ports::Error::Gone => failure(true, format!("NOAUTH {error}")),
                ports::Error::Store(_) => storage(),
            })
        })
    }
}

#[cfg(all(test, not(target_family = "wasm")))]
mod tests;
