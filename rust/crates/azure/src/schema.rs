//! The standalone Azure account and ARM subscription are owned by the host.
//! A restart must never assign existing data to a different owner.
use rusqlite::{OptionalExtension, Transaction};
use tenka_sim_core::Host;
use tenka_sim_core::schema::Result;

use crate::OWNER;
use tenka_sim_rules::azure::{
    self as rules, ACCOUNT, Binding, ENV, SUBSCRIPTION, StorageScope, TENANT,
};

fn storage_scope(row: &rusqlite::Row<'_>) -> rusqlite::Result<StorageScope> {
    Ok(StorageScope {
        account: row.get(0)?,
        environment: row.get(1)?,
        owner: row.get(2)?,
    })
}

pub fn bind(tx: &Transaction<'_>, host: &dyn Host) -> Result<()> {
    let dangling: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM azure_blob_containers c WHERE NOT EXISTS(
            SELECT 1 FROM azure_blob_accounts a WHERE a.environment=c.environment AND a.account=c.account))
         OR EXISTS(SELECT 1 FROM azure_blob_objects b WHERE NOT EXISTS(
            SELECT 1 FROM azure_blob_containers c WHERE c.environment=b.environment AND c.account=b.account AND c.name=b.container))",
        [], |row| row.get(0))?;
    rules::parents(dangling)?;
    let saved:Option<(String,i64)>=tx.query_row(
        "SELECT owner,length(CAST(cursor_key AS BLOB)) FROM azure_blob_accounts WHERE environment=? AND account=?",
        [ENV,ACCOUNT], |row|Ok((row.get(0)?,row.get(1)?))).optional()?;
    if rules::account(
        saved.as_ref().map(|(owner, size)| (owner.as_str(), *size)),
        &OWNER,
    )? == Binding::Create
    {
        let count = tx.query_row("SELECT count(*) FROM azure_blob_accounts", [], |row| {
            row.get(0)
        })?;
        rules::capacity(count)?;
        let mut key = [0; rules::CURSOR_BYTES];
        host.random(&mut key)?;
        if tx.execute(
            "INSERT INTO azure_blob_accounts VALUES(?,?,?,?)",
            rusqlite::params![ENV, ACCOUNT, OWNER, key],
        )? != 1
        {
            return Err("Azure account insert failed".into());
        }
    }
    let queue = || {
        tx.query_row(
            "SELECT account,environment,owner FROM azure_queue_scope WHERE singleton=1",
            [],
            storage_scope,
        )
        .optional()
    };
    if rules::queue(queue()?.as_ref(), &OWNER)? == Binding::Create {
        let occupied=tx.query_row("SELECT EXISTS(SELECT 1 FROM azure_queues) OR EXISTS(SELECT 1 FROM azure_queue_messages)",[],|row|row.get(0))?;
        rules::empty_queue_scope(occupied)?;
        if tx.execute(
            "INSERT INTO azure_queue_scope VALUES(1,?,?,?)",
            [ACCOUNT, ENV, OWNER.get()],
        )? != 1
        {
            return Err("Queue scope insert postcondition failed".into());
        }
        rules::queue_written(queue()?.as_ref(), &OWNER)?;
    }
    tx.execute("INSERT OR IGNORE INTO azure_arm_sequence VALUES(1,1)", [])?;
    tx.execute(
        "INSERT INTO azure_arm_scopes VALUES(?,?,?,?) ON CONFLICT(environment) DO NOTHING",
        [ENV, SUBSCRIPTION, TENANT, OWNER.get()],
    )?;
    let (subscription, tenant, owner): (String, String, String) = tx.query_row(
        "SELECT subscription,tenant,owner FROM azure_arm_scopes WHERE environment=?",
        [ENV],
        |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
    )?;
    rules::arm(&subscription, &tenant, &owner, &OWNER)?;
    tx.execute(
        "INSERT INTO azure_table_scope VALUES(1,?,?,?,0) ON CONFLICT DO NOTHING",
        [ACCOUNT, ENV, OWNER.get()],
    )?;
    let table = tx.query_row(
        "SELECT account,environment,owner FROM azure_table_scope",
        [],
        storage_scope,
    )?;
    rules::table(&table, &OWNER)?;
    #[cfg(all(feature = "keyvault", not(target_family = "wasm")))]
    tx.execute(
        crate::keyvault::EXPIRE,
        [host.unix_millis().div_euclid(1000)],
    )?;
    Ok(())
}
