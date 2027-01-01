//! The CQL native protocol, versions 3 and 4, for Amazon Keyspaces. Each
//! Region that has a keyspace answers on a port of its own, always over TLS,
//! as the endpoint of the Region does.
mod change;
mod clock;
mod encoding;
pub mod frame;
mod lexer;
mod login;
mod number;
mod parse;
mod plan;
mod read;
mod record;
mod schema;
mod session;
mod span;
mod statement;
mod store;
mod system;
mod table;
#[cfg(test)]
mod tests;
mod types;
mod value;
mod view;
mod wire;
mod work;

pub use login::{Proof, Signed};
pub use session::{Message, Reply, Session};
pub use wire::Refusal;

use rusqlite::Connection;
use std::time::Duration;
use tenka_sim_aws_catalog::{dispatch::Fields, value::Failure};

/// Bytes that a word of a statement, a column or a part of its type takes at
/// most.
const PER_TERM: usize = 256;
/// Bytes that checking a byte of a collection takes at most, when its elements
/// are small.
const PER_ELEMENT: usize = 24;
/// Bytes that a field takes which a literal leaves out.
const PER_OMITTED: usize = 40;
/// Words, constants and signs of the statements of one message.
const MAX_TERMS: usize = 65_536;
/// Bytes of a message before the client signed in.
pub const MAX_UNSIGNED: usize = 64 << 10;
pub const MAX_MESSAGE: usize = 2 << 20;
const MAX_ANSWER: usize = 4 << 20;
/// A longer message ends the connection.
pub const MAX_SKIPPED: usize = 256 << 20;
/// Bytes of the keyspace and the text of a prepared statement.
const MAX_PREPARED: usize = u16::MAX as usize;
/// Bytes of all clients together that `Backend::holds` allows.
const MAX_HELD: usize = 128 << 20;
/// What `Backend::turn` gives one statement or batch.
pub const TRANSACTION: Duration = Duration::from_secs(2);
/// A longer turn makes all clients wait afterwards.
pub const QUICK: Duration = Duration::from_millis(50);

/// What a session needs from the simulator and from its connection.
pub trait Backend {
    /// What the identity may do now.
    type Caller;
    /// None when the credentials are no longer valid.
    fn caller(&self) -> Option<Self::Caller>;
    fn allows(&self, caller: &Self::Caller, action: &str, resource: &str) -> bool;
    fn sign_in(&mut self, proof: Proof<'_>) -> bool;
    /// Declare how many bytes the client has in memory from now on. Nothing
    /// changes when that is too much for all clients together.
    fn holds(&self, bytes: usize) -> bool;
    /// Use the store when it is the turn of this client. From then on `spent`
    /// counts the time that is left.
    fn turn<T>(
        &self,
        left: Duration,
        work: impl FnOnce(&Connection) -> Result<T, Refusal>,
    ) -> Result<T, Refusal>;
    fn spent(&self) -> bool;
    /// Run an operation of the control plane, with its checks and its
    /// authorization.
    fn operate(&self, caller: &Self::Caller, operation: &str, input: Fields)
    -> Result<(), Failure>;
    /// Nanoseconds since 1970 began.
    fn now(&self) -> i128;
    /// A clock that nobody sets.
    fn elapsed(&self) -> Duration;
    fn random(&self, bytes: &mut [u8]) -> Result<(), Refusal>;
}

/// The port of a Region.
#[derive(Clone, Debug)]
pub struct Place {
    pub region: String,
    pub account: String,
}
impl Place {
    /// What an identity must be able to read to see the port. Every driver
    /// reads this table first.
    pub fn first_read(&self) -> String {
        self.table("system", "local")
    }
    fn table(&self, keyspace: &str, table: &str) -> String {
        format!(
            "{}table/{table}",
            super::keyspace_arn(&self.region, &self.account, keyspace)
        )
    }
}

/// The Regions that have a port.
pub fn regions(db: &Connection) -> rusqlite::Result<Vec<String>> {
    db.prepare("SELECT DISTINCT region FROM aws_catalog_resources WHERE service=? AND kind='keyspace' ORDER BY region")?
        .query_map([super::SERVICE], |row| row.get(0))?
        .collect()
}
