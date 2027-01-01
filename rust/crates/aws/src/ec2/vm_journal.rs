//! Durable intent and preparation for one provider-owned VM. The backend
//! validates its live state before each mutation. No row can recreate a
//! process, confer ownership, or authorize another launch after restart.
#[cfg(test)]
mod tests;
use super::lease::{self, Database, LIMIT, Owner};
use crate::cloudformation::machines::RECORDS;
use anyhow::{Result, ensure};
use rusqlite::{Connection, OptionalExtension, params};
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

/// Reserves the only attachment of the network card of an acquired machine.
/// The row stays as a cleanup obligation and never permits a second launch.
pub fn reserve_nic(
    db: &Database,
    ctx: &Context,
    expected: &lease::Lease,
    record: &Record,
) -> Result<()> {
    let o = &expected.owner;
    let raw = lease::canonical(record)?;
    let mut conn = checked(db, ctx)?;
    conn.execute_batch(include_str!(
        "../../../../generated/schema/source-aws_ec2_vm_nic_launches.sql"
    ))?;
    let tx = conn.transaction()?;
    ensure!(lease::read(&tx, o)?.0 == *expected, INVALID);
    let changed = tx.execute(
        "INSERT INTO aws_ec2_vm_nic_launches(account,region,instance,record,profile_name,profile_id)
 SELECT ?,?,?,?,?,? WHERE (SELECT count(*) FROM aws_ec2_vm_nic_launches)<?",
        params![
            o.account,
            o.region,
            o.instance,
            raw,
            o.profile_name,
            o.profile_id,
            i64::try_from(LIMIT)?
        ],
    )?;
    ensure!(changed == 1, INVALID);
    tx.commit()?;
    Ok(())
}

/// Removes the records of all machines whose ID begins like this. Nothing may
/// refer to them, and none of these machines may run.
pub fn forget(db: &Database, ctx: &Context, prefix: &str) -> Result<()> {
    let mut conn = checked(db, ctx)?;
    let tx = conn.transaction()?;
    for table in RECORDS {
        if tx.table_exists(None, table)? {
            tx.execute(
                &format!("DELETE FROM {table} WHERE instance GLOB ?||'*'"),
                [prefix],
            )?;
        }
    }
    tx.commit()?;
    Ok(())
}

/// What is left to do for a machine whose owner is gone after a restart.
#[derive(Debug, PartialEq, Eq)]
pub enum Left {
    /// Its process never started, or has already ended.
    Nothing,
    /// Its process can still run, until somebody looks.
    Process(Box<Record>),
}

pub fn left(
    db: &Database,
    ctx: &Context,
    region: &str,
    stack: &str,
    instance: &str,
) -> Result<Left> {
    let conn = checked(db, ctx)?;
    if !conn.table_exists(None, "aws_ec2_instance_runtime")?
        || !conn.table_exists(None, "aws_ec2_vm_backend_intents")?
    {
        return Ok(Left::Nothing);
    }
    let state: Option<String> = conn
        .query_row(
            "SELECT state FROM aws_ec2_instance_runtime WHERE region=? AND stack_id=? AND instance=?",
            params![region, stack, instance],
            |row| row.get(0),
        )
        .optional()?;
    // The record is saved before the process starts.
    let prepared: Option<String> = conn
        .query_row(
            "SELECT prepared FROM aws_ec2_vm_backend_intents WHERE region=? AND instance=?",
            params![region, instance],
            |row| row.get(0),
        )
        .optional()?
        .flatten();
    let Some(prepared) = prepared else {
        return Ok(Left::Nothing);
    };
    let record: Record = serde_json::from_str(&prepared)?;
    Ok(if state == Some(stopped(&record)) {
        Left::Nothing
    } else {
        Left::Process(Box::new(record))
    })
}

fn stopped(record: &Record) -> String {
    format!("stopped:{}", record.uuid)
}

/// The process of this exact plan is gone. Only its own sealed row can say so.
pub fn record_exit(
    db: &Database,
    ctx: &Context,
    plan: &tenka_sim_guest::battle::instance::Plan,
    record: &Record,
) -> Result<()> {
    let d = plan.data();
    checked(db, ctx)?.execute(
        "UPDATE aws_ec2_instance_runtime SET state=?
 WHERE region=? AND stack_id=? AND instance=? AND plan=? AND state='seal_pending'",
        params![
            stopped(record),
            d.region,
            d.stack_id,
            d.instance_id,
            plan.canonical()
        ],
    )?;
    Ok(())
}
