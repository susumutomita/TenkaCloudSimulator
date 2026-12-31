//! Resolve policy generations and default versions before including them in
//! an aggregate. A stale attachment must never silently disappear from it.
use super::{Result, Role, Transaction, ensure, failure, rules};
use rusqlite::OptionalExtension;
use tenka_sim_core::policy::Policy;
use tenka_sim_rules::aws::iam::{Pin, Policy as Record};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};
const PINS: &[Pin] = include!(concat!(env!("OUT_DIR"), "/iam_pins.rs"));

#[derive(PartialEq)]
pub(in crate::iam::roles) struct Reference {
    pub key: String,
    pub id: String,
    pub document: String,
}

fn date(raw: &str) -> Result<OffsetDateTime> {
    OffsetDateTime::parse(raw, &Rfc3339).map_err(|_| failure())
}

pub(super) fn load(tx: &Transaction<'_>, arn: &str) -> Result<Reference> {
    let key = rules::boundary_key(arn).ok_or_else(failure)?;
    let policy = tx
        .query_row(
            "SELECT name,policy_id,path,description,created,updated,default_version,next_version,deleted
             FROM aws_iam_managed_policies
             WHERE name=? AND deleted=0",
            [key],
            |r| {
                Ok(Record {
                    name: r.get(0)?,
                    id: r.get(1)?,
                    path: r.get(2)?,
                    description: r.get(3)?,
                    created: r.get(4)?,
                    updated: r.get(5)?,
                    version: r.get(6)?,
                    next: r.get(7)?,
                    deleted: r.get(8)?,
                })
            },
        )
        .optional()?
        .filter(|p| p.name == key)
        .ok_or_else(|| {
            rules::Error::missing(format!(
                "The policy of the permissions boundary does not exist: {arn}"
            ))
        })?;
    let pin = PINS.iter().find(|p| p.key == key);
    let created = date(&policy.created)?;
    ensure(
        date(&policy.updated)? >= created
            && rules::generation(&policy.id, "ANPA")
            && policy.version > 0
            && policy.version < policy.next
            && policy.path == pin.map_or("/", |p| p.path)
            && rules::managed_text(&policy.description, 1000),
    )?;
    let mut versions = tx.prepare(
        "SELECT version_number,document,created
         FROM aws_iam_managed_policy_versions
         WHERE policy_name=? AND policy_id=?
         ORDER BY version_number",
    )?;
    let mut rows = versions.query((key, &policy.id))?;
    let mut document = None;
    let mut count = 0;
    while let Some(r) = rows.next()? {
        count += 1;
        let number: i64 = r.get(0)?;
        let raw: String = r.get(1)?;
        let timestamp = date(&r.get::<_, String>(2)?)?;
        ensure(
            count <= 5
                && number > 0
                && number < policy.next
                && timestamp >= created
                && rules::managed_document(&raw),
        )?;
        Policy::parse(raw.as_bytes()).map_err(|_| failure())?;
        if let Some(pin) = pin {
            let seconds = timestamp
                .replace_nanosecond(0)
                .map_err(|_| failure())?
                .format(&Rfc3339)
                .map_err(|_| failure())?;
            pin.verify_version(number, &raw, &seconds, count > 1)
                .map_err(|_| failure())?;
        }
        if number == policy.version {
            document = Some(raw)
        }
    }
    let mut attachments = tx.prepare(
        "SELECT a.role_name,a.role_id,r.role_id,r.deleted,a.policy_id
         FROM aws_iam_role_managed_policies a
         LEFT JOIN aws_iam_roles r ON r.name=a.role_name
         WHERE a.policy_name=?",
    )?;
    let mut rows = attachments.query([key])?;
    let mut count = 0;
    while let Some(r) = rows.next()? {
        count += 1;
        let id: String = r.get(1)?;
        ensure(
            count <= 1000
                && rules::role_name(&r.get::<_, String>(0)?)
                && rules::generation(&id, "AROA")
                && id == r.get::<_, String>(2)?
                && r.get::<_, i64>(3)? == 0
                && policy.id == r.get::<_, String>(4)?,
        )?;
    }
    let id = policy.id.clone();
    if let Some(pin) = pin {
        pin.verify(Some(policy)).map_err(|_| failure())?
    }
    Ok(Reference {
        key: key.into(),
        id,
        document: document.ok_or_else(failure)?,
    })
}

pub(in crate::iam::roles) fn attached(tx: &Transaction<'_>, role: &Role) -> Result<Vec<Reference>> {
    let mut query = tx.prepare(
        "SELECT role_id,policy_name,policy_id
         FROM aws_iam_role_managed_policies
         WHERE role_name=?
         ORDER BY policy_name COLLATE NOCASE",
    )?;
    let mut rows = query.query([&role.name])?;
    let mut out = Vec::new();
    while let Some(r) = rows.next()? {
        ensure(out.len() < 20 && role.id == r.get::<_, String>(0)?)?;
        let key: String = r.get(1)?;
        let policy = load(tx, &rules::boundary_arn(&key)).map_err(|_| failure())?;
        ensure(policy.key == key && policy.id == r.get::<_, String>(2)?)?;
        out.push(policy)
    }
    Ok(out)
}
