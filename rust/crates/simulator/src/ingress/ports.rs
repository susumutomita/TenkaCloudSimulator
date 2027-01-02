pub mod docdb;
pub mod keyspaces;
pub mod redis;
use super::{Host, Simulator};
use sha2::{Digest, Sha256};
use tenka_sim_aws::sdk::ports::Identity;
pub use tenka_sim_aws::sdk::ports::Signature;
use tenka_sim_aws_catalog::{
    ports::{self, Reservations},
    store,
};

pub struct PortIdentity(Proof);
enum Proof {
    Token([u8; 32], String),
    Sdk(Identity),
}

impl<H: Host> Reservations for Simulator<H> {
    fn saved(&self, id: &str) -> store::Result<i64> {
        let db = self
            ._state
            .lock()
            .map_err(|_| store::Error::Invalid("port state unavailable"))?;
        ports::saved(&db, id)
    }
    fn remember(&self, id: &str, previous: i64, number: u16) -> store::Result<()> {
        let db = self
            ._state
            .lock()
            .map_err(|_| store::Error::Invalid("port state unavailable"))?;
        ports::remember(&db, id, previous, number)
    }
    fn forget(&self, id: &str) -> store::Result<()> {
        let db = self
            ._state
            .lock()
            .map_err(|_| store::Error::Invalid("port state unavailable"))?;
        ports::forget(&db, id)
    }
}
impl<H: Host> Simulator<H> {
    fn port_access(&self) -> Option<&super::Access> {
        self.access
            .as_ref()
            .filter(|_| self.catalog.ports.is_some() && !self.remote)
    }
    pub fn port_token(&self, token: &[u8]) -> Option<PortIdentity> {
        let digest = Sha256::digest(token).into();
        let user = self
            .port_access()?
            .port_user(digest, self.host.unix_millis())?;
        Some(PortIdentity(Proof::Token(digest, user)))
    }
    pub fn port_password(&self, id: &str, password: &[u8]) -> Option<PortIdentity> {
        let db = self._state.lock().ok()?;
        let identity = self
            .port_access()?
            .authority
            .port_password(id, password, &db, &self.host)?;
        Some(PortIdentity(Proof::Sdk(identity)))
    }
    pub fn port_signed(&self, s: Signature<'_>) -> Option<PortIdentity> {
        let db = self._state.lock().ok()?;
        let identity = self
            .port_access()?
            .authority
            .port_signature(s, &db, &self.host)?;
        Some(PortIdentity(Proof::Sdk(identity)))
    }
    pub fn port_live(&self, id: &PortIdentity) -> Option<String> {
        let access = self.port_access()?;
        match &id.0 {
            Proof::Token(key, expected) => access
                .port_user(*key, self.host.unix_millis())
                .filter(|n| n == expected),
            Proof::Sdk(identity) => {
                let db = self._state.lock().ok()?;
                access
                    .authority
                    .port_live(identity, &db, &self.host)
                    .map(|v| v.0)
            }
        }
    }
}
