//! Storage accounts of the resource catalog. The catalog creates and deletes
//! the accounts besides the one of the configuration, in its own transaction,
//! and shows the same containers as the Blob service.
pub use super::store::{Account, Entity as Container};
use super::store::{Entity, Fields, stamp};
use crate::OWNER;
use crate::storage::{Error, INTERNAL, Result, one};
use rusqlite::params;
use tenka_sim_core::Host;
use tenka_sim_rules::azure::{CURSOR_BYTES, ENV, blob as rules, create_account};

impl Account<'_> {
    /// Whether the owner has the account.
    pub fn exists(&self) -> Result<bool> {
        Ok(self.tx.query_row(
            "SELECT count(*) FROM azure_blob_accounts WHERE environment=? AND account=? AND owner=?",
            [ENV, self.name, OWNER.get()],
            |r| r.get::<_, i64>(0),
        )? == 1)
    }

    pub fn create(&self, host: &dyn Host) -> Result<()> {
        let (accounts, taken) = self.tx.query_row(
            "SELECT count(*),coalesce(sum(environment=? AND account=?),0)>0 FROM azure_blob_accounts",
            [ENV, self.name],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        create_account(self.name, accounts, taken)?;
        // The key signs the listing markers of this account. No client gets it.
        let mut key = [0; CURSOR_BYTES];
        host.random(&mut key).map_err(|_| INTERNAL)?;
        one(self.tx.execute(
            "INSERT INTO azure_blob_accounts VALUES(?,?,?,?)",
            params![ENV, self.name, OWNER, key],
        )?)
    }

    /// Remove the account with its containers and blobs.
    pub fn delete(&self) -> Result<()> {
        for table in ["azure_blob_objects", "azure_blob_containers"] {
            self.tx.execute(
                &format!("DELETE FROM {table} WHERE environment=? AND account=?"),
                [ENV, self.name],
            )?;
        }
        one(self.tx.execute(
            "DELETE FROM azure_blob_accounts WHERE environment=? AND account=? AND owner=?",
            [ENV, self.name, OWNER.get()],
        )?)
    }

    pub fn container(&self, name: &str) -> Result<Option<Container>> {
        if !rules::container_name(name) {
            return Err(Error {
                status: 400,
                code: "InvalidResourceName",
                text: "The container name is not valid.",
            });
        }
        self.find_container(name)
    }

    /// The containers after a name whose names have the prefix, in order.
    pub fn containers(&self, prefix: &str, after: &str, limit: i64) -> Result<Vec<Container>> {
        Ok(self.container_page(prefix, after, limit)?.0)
    }

    /// Create a container, or replace the metadata of one unless it is None.
    pub fn put_container(
        &self,
        host: &dyn Host,
        name: &str,
        metadata: Option<&Fields>,
    ) -> Result<()> {
        let Some(old) = self.container(name)? else {
            self.create_container(host, name, metadata.unwrap_or(&Fields::new()))?;
            return Ok(());
        };
        let Some(fields) = metadata else {
            return Ok(());
        };
        let new = Entity::new(host, name, fields)?;
        self.usage()?.admit(&rules::Write {
            blobs: 0,
            bytes: new.encoded()?.len(),
            freed: old.encoded()?.len(),
        })?;
        one(self.tx.execute(
            "UPDATE azure_blob_containers SET metadata=?,etag=?,modified=? WHERE environment=? AND account=? AND name=?",
            params![new.encoded()?, new.etag, stamp(new.modified)?, ENV, self.name, name],
        )?)
    }

    /// Remove a container with its blobs.
    pub fn delete_container(&self, name: &str) -> Result<()> {
        self.remove_container(name).map(|_| ())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::storage::testing::state;
    use tenka_sim_rules::azure::ACCOUNT;

    #[test]
    fn the_catalog_changes_only_its_own_account() {
        let (mut db, host) = state();
        let tx = db.transaction().unwrap();
        let code = |result: Result<()>| result.unwrap_err().code;
        let account = Account::at(&tx, "teamdata");
        assert!(!account.exists().unwrap());
        account.create(&host).unwrap();
        assert!(account.exists().unwrap());
        assert_eq!(code(account.create(&host)), "StorageAccountAlreadyTaken");
        assert_eq!(
            code(Account::at(&tx, "No").create(&host)),
            "AccountNameInvalid"
        );

        let fields = Fields::from([("Stage".to_owned(), "one".to_owned())]);
        account.put_container(&host, "logs", Some(&fields)).unwrap();
        let first = account.container("logs").unwrap().unwrap();
        assert_eq!(first.metadata["stage"], "one");
        account.put_container(&host, "logs", None).unwrap();
        assert_eq!(account.container("logs").unwrap().unwrap().etag, first.etag);
        account
            .put_container(&host, "logs", Some(&Fields::new()))
            .unwrap();
        let second = account.container("logs").unwrap().unwrap();
        assert!(second.metadata.is_empty() && second.etag != first.etag);
        assert_eq!(
            code(account.put_container(&host, "a--b", None)),
            "InvalidResourceName"
        );

        let other = Account::at(&tx, ACCOUNT);
        other.put_container(&host, "logs", None).unwrap();
        account.put_container(&host, "logs-2", None).unwrap();
        let names = |prefix, after, limit| {
            let list = account.containers(prefix, after, limit).unwrap();
            list.into_iter().map(|c| c.name).collect::<Vec<_>>()
        };
        assert_eq!(names("logs", "", 1), ["logs"]);
        assert_eq!(names("logs", "logs", 5), ["logs-2"]);
        account.delete_container("logs").unwrap();
        assert_eq!(code(account.delete_container("logs")), "ContainerNotFound");
        account.delete().unwrap();
        assert!(!account.exists().unwrap());
        assert!(other.container("logs").unwrap().is_some());
    }
}
