//! Durable intent and preparation for one provider-owned VM. The backend
//! validates its live state before each mutation. No row can recreate a
//! process, confer ownership, or authorize another launch after restart.
#[cfg(test)]
mod tests;
use super::lease::{self, Database, LIMIT, Owner};
use anyhow::{Result, ensure};
use rusqlite::{Connection, params};
use std::sync::MutexGuard;
use tenka_sim_guest::{
    lease::{Action, Intent},
    qga::Context,
    vm::prepare::Record,
};

const INVALID: &str = "guest lease requires reconciliation or has invalid authority/state";

fn lock(db: &Database) -> Result<MutexGuard<'_, Connection>> {
    db.lock().map_err(|_| anyhow::anyhow!(INVALID))
}
fn checked<'a>(db: &'a Database, ctx: &Context) -> Result<MutexGuard<'a, Connection>> {
    ctx.check()?;
    let conn = lock(db)?;
    ctx.check()?;
    // Both writes must commit independently of provider callbacks and any
    // failure in the subsequent acknowledgement read.
    ensure!(conn.is_autocommit(), INVALID);
    Ok(conn)
}

pub fn initialize(db: &Database, owner: &Owner) -> Result<()> {
    ensure!(owner.valid(), INVALID);
    lock(db)?.execute_batch(include_str!(
        "../../../../generated/schema/source-aws_ec2_vm_backend_intents.sql"
    ))?;
    Ok(())
}

pub fn reserve(
    db: &Database,
    ctx: &Context,
    owner: &Owner,
    prior: Option<&Intent>,
    next: &Intent,
    limit: usize,
) -> Result<()> {
    ensure!(owner.valid() && lease::hex(&next.fence), INVALID);
    let raw = lease::canonical(next)?;
    let conn = checked(db, ctx)?;
    let changed = if let Some(old) = prior {
        ensure!(
            old.fence == next.fence
                && matches!(
                    (old.action, old.operation, next.action, next.operation),
                    (Action::Acquire, 1, Action::Contain, 2)
                        | (Action::Contain, 2, Action::Release, 3)
                )
                && (old.action == Action::Acquire || old.lease == next.lease),
            INVALID
        );
        conn.execute(
            "UPDATE aws_ec2_vm_backend_intents SET intent=?
 WHERE account=? AND region=? AND instance=? AND intent=?",
            params![
                raw,
                owner.account,
                owner.region,
                owner.instance,
                lease::canonical(old)?
            ],
        )?
    } else {
        ensure!(
            next.action == Action::Acquire && next.operation == 1 && next.lease.is_empty(),
            INVALID
        );
        conn.execute(
            "INSERT INTO aws_ec2_vm_backend_intents(account,region,instance,intent)
 SELECT ?,?,?,? WHERE (SELECT count(*) FROM aws_ec2_vm_backend_intents)<?",
            params![
                owner.account,
                owner.region,
                owner.instance,
                raw,
                i64::try_from(limit.min(LIMIT))?
            ],
        )?
    };
    ensure!(changed == 1, INVALID);
    Ok(())
}

pub fn persist_prepared(
    db: &Database,
    ctx: &Context,
    owner: &Owner,
    intent: &Intent,
    record: &Record,
) -> Result<()> {
    ensure!(
        owner.valid() && intent.action == Action::Acquire && intent == &record.intent,
        INVALID
    );
    let raw = lease::canonical(intent)?;
    let prepared = lease::canonical(record)?;
    let conn = checked(db, ctx)?;
    let changed = conn.execute(
        "UPDATE aws_ec2_vm_backend_intents SET prepared=?
 WHERE account=? AND region=? AND instance=? AND intent=? AND prepared IS NULL",
        params![prepared, owner.account, owner.region, owner.instance, raw],
    )?;
    ensure!(changed == 1, INVALID);
    ctx.check()?;
    let verified: String = conn.query_row(
        "SELECT prepared FROM aws_ec2_vm_backend_intents
 WHERE account=? AND region=? AND instance=? AND intent=?",
        params![owner.account, owner.region, owner.instance, raw],
        |row| row.get(0),
    )?;
    ensure!(verified == prepared, INVALID);
    Ok(())
}
