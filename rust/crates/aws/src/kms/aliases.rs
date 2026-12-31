// SPDX-License-Identifier: MIT
//! Regional customer aliases. Bootstrap, policy checks, concrete key reads
//! and cursor revision changes share the operation's transaction.
use super::{Error, Input, Result, store};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use tenka_sim_core::Host;
mod page;
#[cfg(test)]
mod tests;

type Check<'a> = dyn FnMut(&str, &str) -> bool + 'a;

fn customer(name: &str) -> bool {
    name.len() <= 256
        && !name.starts_with("alias/aws/")
        && name.strip_prefix("alias/").is_some_and(|s| {
            !s.is_empty()
                && s.bytes()
                    .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'/' | b'_' | b'-'))
        })
}
fn arn(region: &str, name: &str) -> String {
    format!(
        "arn:aws:kms:{region}:{}:{name}",
        tenka_sim_rules::aws::ACCOUNT
    )
}
pub(super) fn authorize(action: &str, resource: &str, allow: &mut Check<'_>) -> Result<()> {
    if allow(action, resource) {
        Ok(())
    } else {
        Err(Error(
            "AccessDeniedException",
            "Local KMS alias permission denied.",
        ))
    }
}

pub(super) fn init(tx: &Transaction<'_>, host: &dyn Host, region: &str) -> Result<()> {
    if !tenka_sim_rules::aws::REGIONS.contains(&region) {
        return Err(Error::invalid());
    }
    let ledger: i64 = tx.query_row(
        "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='aws_kms_keys'",
        [],
        |r| r.get(0),
    )?;
    if ledger != 1 {
        return Err(Error::internal());
    }
    tx.execute_batch("CREATE TABLE IF NOT EXISTS aws_kms_aliases (
 region TEXT NOT NULL,name TEXT NOT NULL,key_id TEXT NOT NULL,target_created REAL NOT NULL,
 created REAL NOT NULL,updated REAL NOT NULL,PRIMARY KEY(region,name),
 FOREIGN KEY(region,key_id) REFERENCES aws_kms_keys(region,key_id) ON DELETE RESTRICT);
 CREATE TABLE IF NOT EXISTS aws_kms_alias_state (
 region TEXT PRIMARY KEY,revision INTEGER NOT NULL CHECK(typeof(revision)='integer' AND revision>=0),
 secret BLOB NOT NULL CHECK(typeof(secret)='blob' AND length(secret)=32));")?;
    let present: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_kms_alias_state WHERE region=?)",
        [region],
        |r| r.get(0),
    )?;
    if !present {
        let mut secret = [0; 32];
        host.random(&mut secret).map_err(|_| Error::internal())?;
        tx.execute(
            "INSERT INTO aws_kms_alias_state VALUES(?,0,?)",
            params![region, &secret[..]],
        )?;
    }
    state(tx, region)?;
    Ok(())
}
fn state(tx: &Transaction<'_>, region: &str) -> Result<(i64, Vec<u8>)> {
    let (revision, secret): (i64, Vec<u8>) = tx.query_row(
        "SELECT revision,secret FROM aws_kms_alias_state WHERE region=?",
        [region],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if !(0..i64::MAX).contains(&revision) || secret.len() != 32 {
        return Err(Error::internal());
    }
    Ok((revision, secret))
}

struct Alias {
    target: String,
    created: f64,
    updated: f64,
}
fn read(tx: &Transaction<'_>, region: &str, name: &str) -> Result<Alias> {
    if !customer(name) {
        return Err(Error::invalid());
    }
    let (alias,created):(Alias,f64)=tx.query_row("SELECT key_id,target_created,created,updated FROM aws_kms_aliases WHERE region=? AND name=?",[region,name],|r|Ok((Alias{target:r.get(0)?,created:r.get(2)?,updated:r.get(3)?},r.get(1)?))).optional()?.ok_or(Error("NotFoundException","KMS alias does not exist in this local region."))?;
    let current = store::read(tx, region, store::id(region, &alias.target)?)?;
    if current.created != created
        || !alias.created.is_finite()
        || alias.created <= 0.0
        || !alias.updated.is_finite()
        || alias.updated < alias.created
    {
        return Err(Error::internal());
    }
    Ok(alias)
}

pub(super) fn selected(value: &str) -> bool {
    value.starts_with("alias/") || value.contains(":alias/")
}

/// Resolve only. The caller must authorize the concrete key ARN in this
/// same transaction before using the key.
pub(super) fn crypto_key(tx: &Transaction<'_>, region: &str, value: &str) -> Result<String> {
    if !selected(value) {
        return Ok(store::id(region, value)?.to_owned());
    }
    let name = if value.starts_with("arn:") {
        value
            .strip_prefix(&arn(region, ""))
            .ok_or_else(Error::invalid)?
    } else {
        value
    };
    Ok(read(tx, region, name)?.target)
}

fn capacity(tx: &Transaction<'_>, region: &str, key: &str, create: bool) -> Result<()> {
    let (total,per_key):(i64,i64)=tx.query_row("SELECT count(*),coalesce(sum(CASE WHEN region=? AND key_id=? THEN 1 ELSE 0 END),0) FROM aws_kms_aliases",[region,key],|r|Ok((r.get(0)?,r.get(1)?)))?;
    if total + i64::from(create) > 1000 || per_key >= 50 {
        return Err(Error(
            "LimitExceededException",
            "Local KMS aliases are limited to 1000 total and 50 per key.",
        ));
    }
    Ok(())
}

fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    input: &Input,
    allow: &mut Check<'_>,
) -> Result<()> {
    let name = &input.alias_name;
    if name.is_empty() {
        return Err(Error::invalid());
    }
    if !customer(name) {
        return Err(Error(
            "InvalidAliasNameException",
            "The customer alias name is invalid.",
        ));
    }
    let id = store::id(region, &input.target_key_id)?;
    authorize("kms:CreateAlias", &arn(region, name), allow)?;
    authorize("kms:CreateAlias", &store::arn(region, id), allow)?;
    let key = store::read(tx, region, id)?;
    if key.state == "PendingDeletion" {
        return Err(store::invalid_state());
    }
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM aws_kms_aliases WHERE region=? AND name=?",
        [region, name],
        |r| r.get(0),
    )?;
    if count != 0 {
        return Err(Error(
            "AlreadyExistsException",
            "KMS alias already exists in this local region.",
        ));
    }
    capacity(tx, region, id, true)?;
    let now = host.unix_millis() as f64 / 1000.0;
    store::require_one(tx.execute(
        "INSERT INTO aws_kms_aliases VALUES(?,?,?,?,?,?)",
        params![region, name, id, key.created, now, now],
    )?)
}

fn update(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    input: &Input,
    allow: &mut Check<'_>,
) -> Result<()> {
    let name = &input.alias_name;
    if !customer(name) {
        return Err(Error::invalid());
    }
    let id = store::id(region, &input.target_key_id)?;
    authorize("kms:UpdateAlias", &arn(region, name), allow)?;
    let old = read(tx, region, name)?;
    authorize("kms:UpdateAlias", &store::arn(region, &old.target), allow)?;
    authorize("kms:UpdateAlias", &store::arn(region, id), allow)?;
    let next = store::read(tx, region, id)?;
    if next.state == "PendingDeletion" {
        return Err(store::invalid_state());
    }
    // Both concrete targets have the single native SYMMETRIC_DEFAULT,
    // ENCRYPT_DECRYPT specification. Re-read the prior ledger entry too.
    store::read(tx, region, store::id(region, &old.target)?)?;
    if old.target != id {
        capacity(tx, region, id, false)?;
    }
    let now = (host.unix_millis() as f64 / 1000.0).max(old.updated);
    store::require_one(tx.execute(
        "UPDATE aws_kms_aliases SET key_id=?,target_created=?,updated=? WHERE region=? AND name=?",
        params![id, next.created, now, region, name],
    )?)
}

fn delete(tx: &Transaction<'_>, region: &str, name: &str, allow: &mut Check<'_>) -> Result<()> {
    if !customer(name) {
        return Err(Error::invalid());
    }
    authorize("kms:DeleteAlias", &arn(region, name), allow)?;
    let alias = read(tx, region, name)?;
    authorize("kms:DeleteAlias", &store::arn(region, &alias.target), allow)?;
    store::require_one(tx.execute(
        "DELETE FROM aws_kms_aliases WHERE region=? AND name=?",
        [region, name],
    )?)
}

pub fn run(
    db: &mut Connection,
    host: &dyn Host,
    region: &str,
    op: &str,
    input: &Input,
    authorize: &mut Check<'_>,
) -> Result<Value> {
    let tx = store::begin(db, host)?;
    init(&tx, host, region)?;
    let result = if op == "ListAliases" {
        page::list(&tx, region, input, authorize)?
    } else {
        match op {
            "CreateAlias" => create(&tx, host, region, input, authorize)?,
            "UpdateAlias" => update(&tx, host, region, input, authorize)?,
            "DeleteAlias" => delete(&tx, region, &input.alias_name, authorize)?,
            _ => return Err(Error::invalid()),
        }
        state(&tx, region)?;
        store::require_one(tx.execute(
            "UPDATE aws_kms_alias_state SET revision=revision+1 WHERE region=?",
            [region],
        )?)?;
        Value::Null
    };
    tx.commit()?;
    Ok(result)
}
