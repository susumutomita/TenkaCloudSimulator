//! Amazon Keyspaces sessions use the same authority as the signed AWS API.
//! Only the issuance marker survives sign-in. The credentials are checked again
//! for every message, and the policy for every table that it names.
use super::{Host, PortIdentity, Proof, Simulator, ports};
use crate::{catalog::operate_for, policy::Snapshot};
use rusqlite::Connection as Db;
use std::time::Duration;
use tenka_sim_aws::sdk::ports::Proof as Signed;
use tenka_sim_aws_catalog::{dispatch::Fields, value::Failure};
use tenka_sim_catalog_data::cql::{self, Backend, Message, Place, Reply, Session};
pub use tenka_sim_catalog_data::cql::{Refusal, TRANSACTION, frame};
use tenka_sim_rules::aws::ACCOUNT;

const TITLE: &str = "Amazon Keyspaces (for Apache Cassandra)";

/// The port of a Region that has a keyspace.
pub struct Endpoint {
    pub view: ports::Open,
    place: Place,
}
impl Endpoint {
    fn new(region: String) -> Self {
        let place = Place {
            region,
            account: ACCOUNT.into(),
        };
        Self {
            view: ports::Open {
                id: format!("keyspaces/{}", place.region),
                service: TITLE.into(),
                region: place.region.clone(),
                resource: place.first_read(),
                protocol: "cql".into(),
                action: "cassandra:Select".into(),
                number: 0,
                secure: true,
            },
            place,
        }
    }
}

/// What the owner of the socket decides about one client.
pub trait Connection {
    fn sign_in(&self);
    fn holds(&self, bytes: usize) -> bool;
    fn spent(&self) -> bool;
    /// Wait until it is the turn of this client. None when the port closes.
    fn turn(&self) -> Option<impl Turn>;
}
pub trait Turn {
    /// Call once the store is free. The client has this time from then on.
    fn begin(&mut self, left: Duration);
}

pub struct Guest {
    region: String,
    session: Session,
    identity: Option<PortIdentity>,
}
impl Guest {
    pub fn new(endpoint: &Endpoint) -> Self {
        Self {
            region: endpoint.place.region.clone(),
            session: Session::new(endpoint.place.clone()),
            identity: None,
        }
    }
    pub fn signed(&self) -> bool {
        self.session.signed()
    }
}

struct Served<'a, H, C> {
    engine: &'a Simulator<H>,
    connection: &'a C,
    region: &'a str,
    identity: &'a mut Option<PortIdentity>,
}
impl<H: Host, C: Connection> Backend for Served<'_, H, C> {
    type Caller = (String, Snapshot);

    fn caller(&self) -> Option<Self::Caller> {
        let identity = self.identity.as_ref()?;
        let name = self.engine.port_live(identity)?;
        let db = self.engine._state.lock().ok()?;
        Some((name, self.engine.redis_policy(&db, identity)?))
    }
    fn allows(&self, (_, policy): &Self::Caller, action: &str, resource: &str) -> bool {
        policy.decision(action, resource).as_str() == "allowed"
    }
    fn sign_in(&mut self, proof: cql::Proof<'_>) -> bool {
        let identity = match proof {
            cql::Proof::Password { user, password } if user.starts_with("TCSIM") => {
                self.engine.port_password(&user, password)
            }
            cql::Proof::Password { password, .. } => self.engine.port_token(password),
            cql::Proof::Signature(signed) => self.engine.port_proof(&Signed {
                access_key_id: signed.access_key,
                scope: &signed.scope,
                time: signed.time,
                text: signed.request.as_bytes(),
                signature: signed.signature,
            }),
        };
        let Some(identity) = identity else {
            return false;
        };
        *self.identity = Some(identity);
        self.connection.sign_in();
        true
    }
    fn holds(&self, bytes: usize) -> bool {
        self.connection.holds(bytes)
    }
    fn turn<T>(
        &self,
        left: Duration,
        work: impl FnOnce(&Db) -> Result<T, Refusal>,
    ) -> Result<T, Refusal> {
        let mut turn = self.connection.turn().ok_or_else(Refusal::store)?;
        let db = self.engine._state.lock().map_err(|_| Refusal::store())?;
        turn.begin(left);
        work(&db)
    }
    fn spent(&self) -> bool {
        self.connection.spent()
    }
    fn operate(
        &self,
        (principal, _): &Self::Caller,
        operation: &str,
        input: Fields,
    ) -> Result<(), Failure> {
        let internal = tenka_sim_aws_catalog::attach::internal;
        let mut turn = self.connection.turn().ok_or_else(internal)?;
        let db = self.engine._state.lock().map_err(|_| internal())?;
        turn.begin(TRANSACTION);
        let identity = self.identity.as_ref().ok_or_else(internal)?;
        let policy = self.engine.redis_policy(&db, identity);
        operate_for(
            (principal, policy.ok_or_else(internal)?),
            ("keyspaces", self.region, operation),
            input,
            &db,
            &self.engine.host,
            &self.engine.catalog,
        )
    }
    fn now(&self) -> i128 {
        self.engine.host.unix_nanos()
    }
    fn elapsed(&self) -> Duration {
        self.engine.host.elapsed()
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), Refusal> {
        self.engine.host.random(bytes).map_err(|_| Refusal::store())
    }
}

impl<H: Host> Simulator<H> {
    pub fn keyspaces_targets(&self) -> (String, Option<Vec<Endpoint>>) {
        let targets = || {
            self.port_access()?;
            let db = self._state.lock().ok()?;
            let regions = cql::regions(&db).ok()?;
            Some(regions.into_iter().map(Endpoint::new).collect())
        };
        (TITLE.into(), targets())
    }
    fn port_proof(&self, signed: &Signed<'_>) -> Option<PortIdentity> {
        let db = self._state.lock().ok()?;
        let authority = &self.port_access()?.authority;
        let identity = authority.port_proof(signed, &db, &self.host)?;
        Some(PortIdentity(Proof::Sdk(identity)))
    }
    pub fn keyspaces_answer(
        &self,
        guest: &mut Guest,
        connection: &impl Connection,
        message: &Message,
    ) -> Result<Reply, Refusal> {
        let mut served = Served {
            engine: self,
            connection,
            region: &guest.region,
            identity: &mut guest.identity,
        };
        guest.session.answer(&mut served, message)
    }
}
