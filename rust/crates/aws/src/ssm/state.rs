//! Durable half of retained guest sessions. The trusted runtime must resolve
//! the exact stack incarnation, authorize the caller and own the channel.
//! These transactions do no guest I/O and issue no channel credentials.
use crate::sdk::Session;
pub use rules::{Error, Event, State};
use rusqlite::{Connection, Transaction, TransactionBehavior, params};
use tenka_sim_core::{Host, id};
use tenka_sim_rules::ssm::state as rules;

#[cfg(test)]
mod tests;

/// Called once by the retained backend on process startup. Old channels
/// cannot survive a restart, including those whose cleanup was interrupted.
pub fn initialize(db: &mut Connection) -> Result<(), Error> {
    let sql = "CREATE TABLE IF NOT EXISTS aws_ssm_sessions(
        id TEXT PRIMARY KEY,region TEXT NOT NULL,stack_id TEXT NOT NULL,
        instance_id TEXT NOT NULL,owner_tag TEXT NOT NULL,owner_ref TEXT NOT NULL,
        state TEXT NOT NULL,expires INTEGER NOT NULL);
        UPDATE aws_ssm_sessions SET state='failed' WHERE state NOT IN ('terminated','failed')";
    db.execute_batch(sql).map_err(|_| Error::Storage)
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Target {
    pub region: String,
    pub stack_id: String,
    pub instance_id: String,
}

pub struct Reservation {
    id: String,
    target: Target,
    owner_tag: String,
    owner_ref: String,
    state: State,
    deadline_ms: i64,
}

fn transaction(db: &mut Connection) -> Result<Transaction<'_>, Error> {
    db.transaction_with_behavior(TransactionBehavior::Immediate)
        .map_err(|_| Error::Storage)
}

impl Reservation {
    pub fn id(&self) -> &str {
        &self.id
    }
    pub fn state(&self) -> State {
        self.state
    }
    pub fn deadline_ms(&self) -> i64 {
        self.deadline_ms
    }
    pub fn target(&self) -> &Target {
        &self.target
    }

    /// Reserve after role validation and target resolution, before opening the channel.
    pub fn reserve(
        db: &mut Connection,
        host: &dyn Host,
        owner: &Session,
        target: Target,
    ) -> Result<Self, Error> {
        let deadline_ms = rules::deadline(
            host.unix_millis(),
            owner.expires(),
            owner.user_id(),
            &target.region,
            &target.stack_id,
            &target.instance_id,
        )?;
        let suffix = id::random_hex::<8>(host).map_err(|_| Error::Entropy)?;
        let record = Self {
            id: format!("{}-{suffix}", owner.user_id()),
            target,
            owner_tag: owner.user_id().into(),
            owner_ref: owner.owner_ref().into(),
            deadline_ms,
            state: State::Starting,
        };
        record.persist(db)?;
        Ok(record)
    }

    fn persist(&self, db: &mut Connection) -> Result<(), Error> {
        let tx = transaction(db)?;
        let count = tx
            .query_row("SELECT count(*) FROM aws_ssm_sessions", [], |r| r.get(0))
            .map_err(|_| Error::Storage)?;
        let reclaim = rules::reclaim(count);
        if reclaim > 0 {
            let sql = "DELETE FROM aws_ssm_sessions WHERE id IN (
                SELECT id FROM aws_ssm_sessions WHERE state IN ('terminated','failed')
                ORDER BY expires LIMIT ?)";
            let rows = tx.execute(sql, [reclaim]).map_err(|_| Error::Storage)?;
            if i64::try_from(rows) != Ok(reclaim) {
                return Err(Error::Quota);
            }
        }
        let target = &self.target;
        let sql = "SELECT EXISTS(SELECT 1 FROM aws_ssm_sessions
            WHERE region=? AND stack_id=? AND instance_id=? AND state NOT IN ('terminated','failed'))";
        let occupied: bool = tx
            .query_row(
                sql,
                [&target.region, &target.stack_id, &target.instance_id],
                |r| r.get(0),
            )
            .map_err(|_| Error::Storage)?;
        if occupied {
            return Err(Error::Occupied);
        }
        let rows = tx
            .execute(
                "INSERT INTO aws_ssm_sessions VALUES(?,?,?,?,?,?,?,?)",
                params![
                    self.id,
                    target.region,
                    target.stack_id,
                    target.instance_id,
                    self.owner_tag,
                    self.owner_ref,
                    self.state.name(),
                    self.deadline_ms.div_euclid(1000)
                ],
            )
            .map_err(|_| Error::Storage)?;
        self.confirm(tx, rows, self.state)
    }

    /// Publish the new state only after SQLite has acknowledged, returned
    /// the same binding and committed the update. The old state is retryable.
    pub fn transition(&mut self, db: &mut Connection, event: Event) -> Result<(), Error> {
        let next = self.state.transition(event)?;
        let tx = transaction(db)?;
        let target = &self.target;
        let sql = "UPDATE aws_ssm_sessions SET state=? WHERE id=? AND region=? AND stack_id=?
            AND instance_id=? AND owner_tag=? AND owner_ref=? AND expires=? AND state=?";
        let rows = tx
            .execute(
                sql,
                params![
                    next.name(),
                    self.id,
                    target.region,
                    target.stack_id,
                    target.instance_id,
                    self.owner_tag,
                    self.owner_ref,
                    self.deadline_ms.div_euclid(1000),
                    self.state.name()
                ],
            )
            .map_err(|_| Error::Storage)?;
        self.confirm(tx, rows, next)?;
        self.state = next;
        Ok(())
    }

    fn confirm(&self, tx: Transaction<'_>, rows: usize, state: State) -> Result<(), Error> {
        if rows != 1 {
            return Err(Error::NotAcknowledged);
        }
        let target = &self.target;
        let sql = "SELECT EXISTS(SELECT 1 FROM aws_ssm_sessions
            WHERE id=? AND region=? AND stack_id=? AND instance_id=?
            AND owner_tag=? AND owner_ref=? AND expires=? AND state=?)";
        let matches: bool = tx
            .query_row(
                sql,
                params![
                    self.id,
                    target.region,
                    target.stack_id,
                    target.instance_id,
                    self.owner_tag,
                    self.owner_ref,
                    self.deadline_ms.div_euclid(1000),
                    state.name()
                ],
                |r| r.get(0),
            )
            .map_err(|_| Error::Storage)?;
        if !matches {
            return Err(Error::NotAcknowledged);
        }
        tx.commit().map_err(|_| Error::Storage)
    }
}
