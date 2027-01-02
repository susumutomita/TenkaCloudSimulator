//! Managed policy operations run under the IAM Query caller's transaction.
//! The same generation checks protect reads, aggregate rebuilds and mutations.
use super::{
    Error, Host, Result, Role, Transaction, clock, ensure, failure, frame, id, managed, one, rules,
    sync,
};
use rules::policy_store as guard;
use rusqlite::{OptionalExtension, params};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

mod attachments;
pub use attachments::{attached, attachment};

#[derive(Debug, PartialEq, Eq)]
pub struct Policy {
    pub key: String,
    pub name: String,
    pub id: String,
    pub arn: String,
    pub path: String,
    pub description: String,
    pub default_version: String,
    pub created: String,
    pub updated: String,
    pub attachments: i64,
    pub boundaries: i64,
}
#[derive(Debug, PartialEq, Eq)]
pub struct Version {
    pub id: String,
    pub is_default: bool,
    pub created: String,
    pub document: String,
}
#[derive(Debug, PartialEq, Eq)]
struct Record {
    policy: Policy,
    versions: Vec<Version>,
    next: i64,
    default: i64,
}

fn timestamp(host: &dyn Host) -> Result<String> {
    clock::timestamp(host).map_err(|_| failure())
}
fn formatted(value: &str) -> Result<String> {
    OffsetDateTime::parse(value, &Rfc3339)
        .map_err(|_| failure())?
        .format(&Rfc3339)
        .map_err(|_| failure())
}
fn validate_document(raw: &str) -> Result<()> {
    if !rules::managed_document(raw)
        || serde_json::from_str::<&serde_json::value::RawValue>(raw).is_err()
    {
        return Err(rules::Error::malformed(
            "Use a Latin-1 IAM JSON document of at most32KiB and6144 compact characters.",
        )
        .into());
    }
    tenka_sim_core::policy::Policy::parse(raw.as_bytes())
        .map_err(|_| rules::Error::malformed("Use the supported identity-policy grammar."))?;
    Ok(())
}

fn read(tx: &Transaction<'_>, arn: &str) -> Result<Record> {
    let key = rules::boundary_key(arn).ok_or_else(|| {
        rules::Error::new(
            "InvalidInput",
            "Use an explicit root-path customer policy ARN in the local account.",
        )
    })?;
    let (saved, deleted) = tx
        .query_row(
            "SELECT name,deleted FROM aws_iam_managed_policies WHERE name=?",
            [key],
            |row| Ok((row.get::<_, String>(0)?, row.get::<_, i64>(1)?)),
        )
        .optional()?
        .filter(|(_, deleted)| *deleted != 1)
        .ok_or_else(|| rules::Error::missing("The customer managed policy does not exist."))?;
    if rules::boundary_arn(&saved) != arn {
        return Err(rules::Error::missing("The exact customer policy ARN does not exist.").into());
    }
    ensure(deleted == 0)?;
    // Validate the entire version set, pins and referring generations using
    // the very same loader used by inline writes and permissions boundaries.
    let reference = managed::load(tx, arn)?;
    let (path, description, created, updated, default, next, attachments, boundaries) = tx
        .query_row(
            "SELECT path,description,created,updated,default_version,next_version,
          (SELECT count(*) FROM aws_iam_role_managed_policies WHERE policy_name=?1),
          (SELECT count(*) FROM aws_iam_role_boundaries WHERE policy_name=?1)
         FROM aws_iam_managed_policies WHERE name=?1 AND policy_id=?2",
            (key, &reference.id),
            |r| {
                Ok((
                    r.get(0)?,
                    r.get(1)?,
                    r.get::<_, String>(2)?,
                    r.get::<_, String>(3)?,
                    r.get::<_, i64>(4)?,
                    r.get(5)?,
                    r.get(6)?,
                    r.get(7)?,
                ))
            },
        )?;
    let mut stmt=tx.prepare("SELECT version_number,document,created FROM aws_iam_managed_policy_versions WHERE policy_name=? AND policy_id=? ORDER BY version_number")?;
    let mut rows = stmt.query((key, &reference.id))?;
    let mut versions = Vec::new();
    while let Some(row) = rows.next()? {
        let number: i64 = row.get(0)?;
        versions.push(Version {
            id: format!("v{number}"),
            is_default: number == default,
            document: row.get(1)?,
            created: formatted(&row.get::<_, String>(2)?)?,
        });
    }
    let policy = Policy {
        key: key.into(),
        name: key.strip_prefix("/aws/").unwrap_or(key).into(),
        id: reference.id,
        arn: arn.into(),
        path,
        description,
        default_version: format!("v{default}"),
        created: formatted(&created)?,
        updated: formatted(&updated)?,
        attachments,
        boundaries,
    };
    Ok(Record {
        policy,
        versions,
        next,
        default,
    })
}

pub fn get(tx: &Transaction<'_>, arn: &str) -> Result<Policy> {
    Ok(read(tx, arn)?.policy)
}
pub fn list(tx: &Transaction<'_>, after: &str, limit: usize) -> Result<Vec<Policy>> {
    guard::page(after, limit, false, false)?;
    let mut query=tx.prepare("SELECT name FROM aws_iam_managed_policies WHERE deleted=0 AND name NOT LIKE '/%' AND name>? COLLATE NOCASE ORDER BY name COLLATE NOCASE LIMIT ?")?;
    let names = query
        .query_map((after, limit as i64), |r| r.get::<_, String>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    names
        .into_iter()
        .map(|key| get(tx, &rules::boundary_arn(&key)))
        .collect()
}
pub fn versions(tx: &Transaction<'_>, arn: &str) -> Result<(Policy, Vec<Version>)> {
    let record = read(tx, arn)?;
    Ok((record.policy, record.versions))
}
fn no_version() -> Error {
    rules::Error::missing("The policy version does not exist.").into()
}
pub fn version(tx: &Transaction<'_>, arn: &str, id: &str) -> Result<Version> {
    guard::version_number(id)?;
    read(tx, arn)?
        .versions
        .into_iter()
        .find(|v| v.id == id)
        .ok_or_else(no_version)
}

pub fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    name: &str,
    description: &str,
    document: &str,
) -> Result<Policy> {
    create_for_stack(tx, host, name, description, document, "")
}

pub fn create_for_stack(
    tx: &Transaction<'_>,
    host: &dyn Host,
    name: &str,
    description: &str,
    document: &str,
    stack_id: &str,
) -> Result<Policy> {
    guard::customer(name, description)?;
    validate_document(document)?;
    let random = id::random_hex::<16>(host).map_err(|_| failure())?;
    let id = format!("ANPA{}", random[..16].to_ascii_uppercase());
    let arn = rules::boundary_arn(name);
    let old = tx
        .query_row(
            "SELECT policy_id,deleted FROM aws_iam_managed_policies WHERE name=?",
            [name],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, i64>(1)?)),
        )
        .optional()?;
    let reserved=tx.prepare("SELECT 1 FROM sqlite_master WHERE type='table' AND name='aws_cfn_ownership'")?.exists([])?&&
        tx.prepare("SELECT 1 FROM aws_cfn_ownership WHERE kind='AWS::IAM::ManagedPolicy' AND lower(physical_id)=lower(?) AND stack_id<>?")?.exists((&arn,stack_id))?;
    let count = tx.query_row(
        "SELECT count(*) FROM aws_iam_managed_policies WHERE name NOT LIKE '/%'",
        [],
        |r| r.get(0),
    )?;
    guard::claim(
        old.as_ref().map(|(_, deleted)| *deleted != 0),
        reserved,
        count,
    )?;
    if let Some((prior, deleted)) = old {
        ensure(deleted == 1 && rules::generation(&prior, "ANPA"))?;
        let remaining: i64 = tx.query_row(
            "SELECT (SELECT count(*) FROM aws_iam_managed_policy_versions WHERE policy_name=?1)
          +(SELECT count(*) FROM aws_iam_role_managed_policies WHERE policy_name=?1)
          +(SELECT count(*) FROM aws_iam_role_boundaries WHERE policy_name=?1)",
            [name],
            |r| r.get(0),
        )?;
        ensure(remaining == 0)?;
    }
    let now = timestamp(host)?;
    one(tx.execute("INSERT INTO aws_iam_managed_policies(name,policy_id,path,description,created,updated,default_version,next_version,deleted)
        VALUES(?1,?2,'/',?3,?4,?4,1,2,0)
        ON CONFLICT(name) DO UPDATE SET name=excluded.name,policy_id=excluded.policy_id,path=excluded.path,
        description=excluded.description,created=excluded.created,updated=excluded.updated,default_version=1,next_version=2,deleted=0",
        params![name,id,description,now])?)?;
    one(tx.execute("INSERT INTO aws_iam_managed_policy_versions(policy_name,policy_id,version_number,document,created) VALUES(?,?,1,?,?)",
        params![name,id,document,now])?)?;
    get(tx, &arn)
}

pub fn delete(tx: &Transaction<'_>, arn: &str) -> Result<()> {
    guard::writable(arn)?;
    let record = read(tx, arn)?;
    let p = record.policy;
    guard::deletable(p.attachments, p.boundaries, record.versions.len())?;
    one(tx.execute("DELETE FROM aws_iam_managed_policy_versions WHERE policy_name=? AND policy_id=? AND version_number=?",params![p.key,p.id,record.default])?)?;
    one(tx.execute(
        "UPDATE aws_iam_managed_policies SET deleted=1 WHERE name=? AND policy_id=? AND deleted=0",
        (&p.key, &p.id),
    )?)
}

pub fn create_version(
    tx: &Transaction<'_>,
    host: &dyn Host,
    arn: &str,
    document: &str,
    set_default: bool,
) -> Result<Version> {
    guard::writable(arn)?;
    validate_document(document)?;
    let record = read(tx, arn)?;
    let p = record.policy;
    let number = record.next;
    let next = guard::next_version(record.versions.len(), number)?;
    let created = timestamp(host)?;
    one(tx.execute("INSERT INTO aws_iam_managed_policy_versions(policy_name,policy_id,version_number,document,created)
        VALUES(?,?,?,?,?)",params![p.key,p.id,number,document,created])?)?;
    let default = if set_default { number } else { record.default };
    one(tx.execute("UPDATE aws_iam_managed_policies SET next_version=?,default_version=?,updated=? WHERE name=? AND policy_id=? AND deleted=0",
        params![next,default,created,p.key,p.id])?)?;
    if set_default {
        attachments::sync_all(tx, &p)?
    }
    read(tx, arn)?;
    Ok(Version {
        id: format!("v{number}"),
        is_default: set_default,
        created,
        document: document.into(),
    })
}

fn edit_version(tx: &Transaction<'_>, arn: &str, id: &str) -> Result<(Record, i64)> {
    guard::writable(arn)?;
    let number = guard::version_number(id)?;
    let record = read(tx, arn)?;
    let number = number
        .filter(|_| record.versions.iter().any(|v| v.id == id))
        .ok_or_else(no_version)?;
    Ok((record, number))
}
pub fn set_default(tx: &Transaction<'_>, host: &dyn Host, arn: &str, id: &str) -> Result<()> {
    let (record, number) = edit_version(tx, arn, id)?;
    let p = record.policy;
    one(tx.execute("UPDATE aws_iam_managed_policies SET default_version=?,updated=? WHERE name=? AND policy_id=? AND deleted=0",
        params![number,timestamp(host)?,p.key,p.id])?)?;
    attachments::sync_all(tx, &p)
}
pub fn delete_version(tx: &Transaction<'_>, _host: &dyn Host, arn: &str, id: &str) -> Result<()> {
    let (record, number) = edit_version(tx, arn, id)?;
    guard::remove_version(number == record.default)?;
    one(tx.execute("DELETE FROM aws_iam_managed_policy_versions WHERE policy_name=? AND policy_id=? AND version_number=?",
        params![record.policy.key,record.policy.id,number])?)
}

#[cfg(test)]
mod tests;
