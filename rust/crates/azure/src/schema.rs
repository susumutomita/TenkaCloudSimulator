//! The standalone Azure account and ARM subscription are owned by the host.
//! A restart must never assign existing data to a different owner.
use rusqlite::{OptionalExtension, Transaction};
use tenka_sim_core::Host;
use tenka_sim_core::schema::Result;

const ENV: &str = "local";
const ACCOUNT: &str = "tenkacloudlocal";
const OWNER: &str = "simulator-admin";
const SUBSCRIPTION: &str = "00000000-0000-4000-8000-000000000001";
const TENANT: &str = "00000000-0000-4000-8000-000000000000";

pub fn bind(tx: &Transaction<'_>, host: &dyn Host) -> Result<()> {
    let dangling: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM azure_blob_containers c WHERE NOT EXISTS(
            SELECT 1 FROM azure_blob_accounts a WHERE a.environment=c.environment AND a.account=c.account))
         OR EXISTS(SELECT 1 FROM azure_blob_objects b WHERE NOT EXISTS(
            SELECT 1 FROM azure_blob_containers c WHERE c.environment=b.environment AND c.account=b.account AND c.name=b.container))",
        [], |row| row.get(0))?;
    if dangling {
        return Err("orphan Azure account/container state preserved; no automatic adoption".into());
    }
    let matches: Option<bool> = tx.query_row(
        "SELECT owner=? AND length(CAST(cursor_key AS BLOB))=32 FROM azure_blob_accounts WHERE environment=? AND account=?",
        [OWNER, ENV, ACCOUNT], |row| row.get(0)).optional()?;
    match matches {
        Some(false) => {
            return Err(
                "Azure account ownership or cursor secret drift; preserved for explicit repair"
                    .into(),
            );
        }
        None => {
            if tx.query_row("SELECT count(*) FROM azure_blob_accounts", [], |r| {
                r.get::<_, i64>(0)
            })? >= 1000
            {
                return Err("local Azure account fixture limit reached".into());
            }
            let mut key = [0; 32];
            host.random(&mut key)?;
            if tx.execute(
                "INSERT INTO azure_blob_accounts VALUES(?,?,?,?)",
                rusqlite::params![ENV, ACCOUNT, OWNER, key],
            )? != 1
            {
                return Err("Azure account insert failed".into());
            }
        }
        Some(true) => {}
    }
    let queue = || {
        tx.query_row(
        "SELECT account=? AND environment=? AND owner=? FROM azure_queue_scope WHERE singleton=1",
        [ACCOUNT, ENV, OWNER], |row| row.get::<_,bool>(0)).optional()
    };
    match queue()? {
        None => {
            if tx.query_row("SELECT EXISTS(SELECT 1 FROM azure_queues) OR EXISTS(SELECT 1 FROM azure_queue_messages)", [], |r| r.get::<_,bool>(0))? {
                return Err("Queue scope missing with existing data; explicit repair required".into());
            }
            if tx.execute(
                "INSERT INTO azure_queue_scope VALUES(1,?,?,?)",
                [ACCOUNT, ENV, OWNER],
            )? != 1
                || queue()? != Some(true)
            {
                return Err("Queue scope insert postcondition failed".into());
            }
        }
        Some(false) => return Err("Queue account/environment/owner drift".into()),
        Some(true) => {}
    }
    tx.execute("INSERT OR IGNORE INTO azure_arm_sequence VALUES(1,1)", [])?;
    tx.execute(
        "INSERT INTO azure_arm_scopes VALUES(?,?,?,?) ON CONFLICT(environment) DO NOTHING",
        [ENV, SUBSCRIPTION, TENANT, OWNER],
    )?;
    if !tx.query_row(
        "SELECT subscription=? AND tenant=? AND owner=? FROM azure_arm_scopes WHERE environment=?",
        [SUBSCRIPTION, TENANT, OWNER, ENV],
        |r| r.get::<_, bool>(0),
    )? {
        return Err("azure ARM subscription, tenant or owner drift; the persisted binding is preserved for explicit repair".into());
    }
    tx.execute(
        "INSERT INTO azure_table_scope VALUES(1,?,?,?,0) ON CONFLICT DO NOTHING",
        [ACCOUNT, ENV, OWNER],
    )?;
    if !tx.query_row(
        "SELECT account=? AND environment=? AND owner=? FROM azure_table_scope",
        [ACCOUNT, ENV, OWNER],
        |r| r.get::<_, bool>(0),
    )? {
        return Err("the tables in the state file belong to another account, environment or owner of Azure Table Storage".into());
    }
    Ok(())
}
