//! Queues of the storage accounts that the resource catalog made, in its own
//! transaction. The catalog and the Queue service show the same queues.
use super::store;
use crate::storage::{Error, Result, refuse};
use rusqlite::{Transaction, params};
use tenka_sim_core::Host;
use tenka_sim_rules::azure::queue::queue_name;

pub(super) const NAME: Error = refuse(400, "InvalidResourceName");

/// A storage account besides the one of the configuration.
#[derive(Clone, Copy)]
pub struct Account<'a> {
    tx: &'a Transaction<'a>,
    name: &'a str,
}

#[derive(Clone, Debug, PartialEq)]
pub struct QueueState {
    pub name: String,
    pub messages: i64,
}

/// The stored name of a queue of such an account. No queue name has a slash,
/// so it never meets a queue of the configured account.
pub(super) fn scoped(account: &str, queue: &str) -> String {
    format!("{account}/{queue}")
}

impl<'a> Account<'a> {
    pub fn at(tx: &'a Transaction<'a>, name: &'a str) -> Self {
        Self { tx, name }
    }

    fn stored(&self, queue: &str) -> Result<String> {
        if !queue_name(queue) {
            return Err(NAME);
        }
        Ok(scoped(self.name, queue))
    }

    pub fn queue(&self, host: &dyn Host, name: &str) -> Result<Option<QueueState>> {
        let stored = self.stored(name)?;
        if !store::exists(self.tx, &stored)? {
            return Ok(None);
        }
        let messages = self.tx.query_row(
            "SELECT count(*) FROM azure_queue_messages WHERE queue=? AND expires>?",
            params![stored, store::now(host)],
            |r| r.get(0),
        )?;
        Ok(Some(QueueState {
            name: name.to_owned(),
            messages,
        }))
    }

    /// The names after a name that have the prefix, in order.
    pub fn queues(&self, prefix: &str, after: &str, limit: i64) -> Result<Vec<String>> {
        let own = scoped(self.name, "");
        let start = own.len() as i64;
        Ok(self
            .tx
            .prepare(
                "SELECT substr(name,?1+1) FROM azure_queues WHERE substr(name,1,?1)=?2 AND name>?3
                 AND substr(name,?1+1,length(?4))=?4 ORDER BY name LIMIT ?5",
            )?
            .query_map(
                params![start, own, scoped(self.name, after), prefix, limit],
                |r| r.get(0),
            )?
            .collect::<rusqlite::Result<_>>()?)
    }

    /// Create a queue if there is none.
    pub fn put_queue(&self, name: &str) -> Result<()> {
        store::create(self.tx, &self.stored(name)?).map(|_| ())
    }

    /// Remove a queue, if there is one, with its messages.
    pub fn delete_queue(&self, name: &str) -> Result<()> {
        store::delete(self.tx, &self.stored(name)?)
    }

    /// Remove every queue of the account with its messages.
    pub fn delete(&self) -> Result<()> {
        let own = scoped(self.name, "");
        store::remove(
            self.tx,
            "azure_queues",
            "substr(name,1,?)=?",
            &[&(own.len() as i64), &own],
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::storage::testing::state;

    #[test]
    fn queues_of_two_accounts_do_not_meet() {
        let (mut db, host) = state();
        let tx = db.transaction().unwrap();
        let (one, two) = (Account::at(&tx, "one1"), Account::at(&tx, "two2"));
        for account in [one, two] {
            for name in ["jobs", "jobs-2", "mail"] {
                account.put_queue(name).unwrap();
                account.put_queue(name).unwrap();
            }
        }
        assert_eq!(one.queue(&host, "jobs").unwrap().unwrap().messages, 0);
        assert_eq!(one.queue(&host, "none").unwrap(), None);
        assert_eq!(one.put_queue("Jobs").unwrap_err().code, NAME.code);
        assert_eq!(one.queues("jobs", "", 9).unwrap(), ["jobs", "jobs-2"]);
        assert_eq!(one.queues("", "jobs", 1).unwrap(), ["jobs-2"]);
        one.delete_queue("jobs").unwrap();
        one.delete_queue("jobs").unwrap();
        assert_eq!(one.queue(&host, "jobs").unwrap(), None);
        one.delete().unwrap();
        assert!(one.queues("", "", 9).unwrap().is_empty());
        assert_eq!(two.queues("", "", 9).unwrap().len(), 3);
    }
}
