//! Writes are checked against the generation and state that were authorized.
//! A failed comparison rolls back the role, inline documents and aggregate.
use super::{Error, Result, Role, document, failure, get, read, rules};
use rusqlite::{OptionalExtension, Transaction, params};
use std::collections::BTreeMap;
use tenka_sim_core::{Host, clock, id, policy::Policy};
pub(super) mod managed;
pub(super) mod policies;

pub(super) fn one(count: usize) -> Result<()> {
    ensure(count == 1)
}

fn ensure(ok: bool) -> Result<()> {
    ok.then_some(()).ok_or_else(failure)
}

pub(super) fn missing() -> Error {
    rules::Error::missing("Inline policy does not exist.").into()
}

fn has_links(tx: &Transaction<'_>, name: &str) -> Result<bool> {
    Ok(tx.query_row(
        "SELECT EXISTS(SELECT 1
         FROM aws_iam_role_policies
         WHERE role_name=?1) OR EXISTS(SELECT 1
         FROM aws_iam_role_managed_policies
         WHERE role_name=?1)",
        [name],
        |r| r.get(0),
    )?)
}

fn has_profiles(tx: &Transaction<'_>, name: &str) -> Result<bool> {
    Ok(tx
        .prepare("SELECT 1 FROM aws_iam_instance_profile_roles WHERE role_name=?")?
        .exists([name])?)
}

fn identity(tx: &Transaction<'_>, name: &str) -> Result<bool> {
    Ok(tx
        .prepare("SELECT 1 FROM identity_policies WHERE lower(name)=lower(?)")?
        .exists([name])?)
}

fn empty(tx: &Transaction<'_>, name: &str) -> Result<()> {
    ensure(
        !has_links(tx, name)?
            && !has_profiles(tx, name)?
            && !identity(tx, name)?
            && !tx
                .prepare("SELECT 1 FROM aws_iam_role_boundaries WHERE role_name=?")?
                .exists([name])?,
    )
}

pub(super) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    name: &str,
    trust: &str,
    description: &str,
    duration: i64,
) -> Result<Role> {
    create_for_stack(tx, host, name, trust, description, duration, "")
}

pub(super) fn create_for_stack(
    tx: &Transaction<'_>,
    host: &dyn Host,
    name: &str,
    trust: &str,
    description: &str,
    duration: i64,
    stack_id: &str,
) -> Result<Role> {
    document::trust(trust)?;
    let random = id::random_hex::<16>(host).map_err(|_| failure())?;
    let existing = tx
        .query_row(
            "SELECT deleted FROM aws_iam_roles WHERE name=?",
            [name],
            |r| r.get::<_, bool>(0),
        )
        .optional()?;
    if existing == Some(false) || identity(tx, name)? {
        return Err(rules::Error::new(
            "EntityAlreadyExists",
            "A role or legacy identity with this name already exists.",
        )
        .into());
    }
    let claims = tx
        .prepare("SELECT 1 FROM sqlite_master WHERE type='table' AND name='aws_cfn_ownership'")?
        .exists([])?;
    if claims
        && tx
            .prepare(
                "SELECT 1
                 FROM aws_cfn_ownership
                 WHERE kind='AWS::IAM::Role' AND lower(physical_id)=lower(?) AND stack_id<>?",
            )?
            .exists((name, stack_id))?
    {
        return Err(rules::Error::new(
            "EntityAlreadyExists",
            "The role name is reserved by a stack, including drifted resources.",
        )
        .into());
    }
    if existing.is_none()
        && tx.query_row("SELECT count(*) FROM aws_iam_roles", [], |r| {
            r.get::<_, i64>(0)
        })? >= 1000
    {
        return Err(rules::Error::limit(
            "Local active and retired native role claims are limited to1000.",
        )
        .into());
    }
    empty(tx, name)?;
    let role = Role {
        name: name.into(),
        id: format!("AROA{}", random[..16].to_ascii_uppercase()),
        trust: trust.into(),
        description: description.into(),
        duration,
        created: clock::timestamp(host).map_err(|_| failure())?,
        boundary: String::new(),
    };
    one(tx.execute(
        "INSERT INTO aws_iam_roles(name,role_id,trust,created,description,duration,deleted)
         VALUES(?,?,?,?,?,?,0)
         ON CONFLICT(name) DO UPDATE SET
         name=excluded.name,role_id=excluded.role_id,
         trust=excluded.trust,created=excluded.created,
         description=excluded.description,duration=excluded.duration,deleted=0",
        params![name, role.id, trust, role.created, description, duration],
    )?)?;
    sync(tx, &role)?;
    ensure(get(tx, name)? == role)?;
    empty(tx, name)?;
    Ok(role)
}

#[derive(PartialEq)]
struct Frame {
    inline: BTreeMap<String, String>,
    attached: Vec<managed::Reference>,
}

fn frame(tx: &Transaction<'_>, role: &Role) -> Result<Frame> {
    let mut query = tx.prepare(
        "SELECT name,document FROM aws_iam_role_policies WHERE role_name=? ORDER BY name",
    )?;
    let inline = query
        .query_map([&role.name], |r| Ok((r.get(0)?, r.get(1)?)))?
        .collect::<rusqlite::Result<_>>()?;
    let attached = managed::attached(tx, role)?;
    Ok(Frame { inline, attached })
}

fn sync(tx: &Transaction<'_>, role: &Role) -> Result<()> {
    let name = &role.name;
    ensure(rules::generation(&role.id, "AROA") && rules::role_name(name))?;
    let saved = frame(tx, role)?;
    if saved.inline.len() > 10 {
        return Err(rules::Error::limit("Local roles support10inline policies.").into());
    }
    let managed: Vec<_> = saved.attached.into_iter().map(|p| p.document).collect();
    let boundary = if role.boundary.is_empty() {
        None
    } else {
        let policy = managed::load(tx, &role.boundary).map_err(|_| failure())?;
        ensure(
            tx.prepare(
                "SELECT 1
                 FROM aws_iam_role_boundaries
                 WHERE role_name=? AND role_id=? AND policy_id=?",
            )?
            .exists((name, &role.id, &policy.id))?,
        )?;
        Some(policy.document)
    };
    let aggregate = document::aggregate(saved.inline.values(), &managed, boundary.as_deref())?;
    let old = tx
        .query_row(
            "SELECT document FROM identity_policies WHERE name=?",
            [name],
            |r| r.get::<_, String>(0),
        )
        .optional()?;
    if let Some(raw) = old.as_ref() {
        Policy::parse_role(raw.as_bytes()).map_err(|_| failure())?;
    }
    let Some(doc) = aggregate else {
        ensure(
            tx.execute("DELETE FROM identity_policies WHERE name=?", [name])?
                == usize::from(old.is_some()),
        )?;
        return ensure(!identity(tx, name)?);
    };
    if old.is_none()
        && tx.query_row("SELECT count(*) FROM identity_policies", [], |r| {
            r.get::<_, i64>(0)
        })? >= 1000
    {
        return Err(
            rules::Error::limit("Local identity-policy state is limited to1000records.").into(),
        );
    }
    if doc.len() > rules::MAX_DOCUMENT {
        return Err(rules::Error::limit("Local aggregate role policy exceeds32KiB.").into());
    }
    one(tx.execute(
        "INSERT INTO identity_policies(name,document)
         VALUES(?,?)
         ON CONFLICT(name) DO UPDATE SET document=excluded.document",
        (name, &doc),
    )?)?;
    ensure(
        tx.prepare("SELECT 1 FROM identity_policies WHERE name=? AND document=?")?
            .exists((name, &doc))?,
    )
}

pub(super) fn mutate(
    tx: &Transaction<'_>,
    role: &Role,
    policy: &str,
    raw: Option<&str>,
) -> Result<()> {
    if let Some(doc) = raw {
        rules::check_inline(policy, doc)?;
        Policy::parse(doc.as_bytes()).map_err(|e| rules::Error::malformed(e.to_string()))?;
    }
    let mut expected = frame(tx, role)?;
    if let Some(doc) = raw {
        expected.inline.insert(policy.into(), doc.into());
        one(tx.execute(
            "INSERT INTO aws_iam_role_policies(role_name,name,document)
             VALUES(?,?,?)
             ON CONFLICT(role_name,name) DO UPDATE SET document=excluded.document",
            (&role.name, policy, doc),
        )?)?;
    } else {
        expected.inline.remove(policy).ok_or_else(missing)?;
        one(tx.execute(
            "DELETE FROM aws_iam_role_policies WHERE role_name=? AND name=?",
            (&role.name, policy),
        )?)?;
    }
    sync(tx, role)?;
    ensure(get(tx, &role.name)? == *role && expected == frame(tx, role)?)
}

pub(super) fn set_boundary(tx: &Transaction<'_>, role: &mut Role, arn: &str) -> Result<()> {
    if arn.is_empty() {
        if role.boundary.is_empty() {
            return Err(rules::Error::missing("The role has no permissions boundary.").into());
        }
        one(tx.execute(
            "DELETE FROM aws_iam_role_boundaries WHERE role_name=? AND role_id=?",
            (&role.name, &role.id),
        )?)?;
    } else {
        let policy = managed::load(tx, arn)?;
        one(tx.execute(
            "INSERT INTO aws_iam_role_boundaries(role_name,role_id,policy_name,policy_id)
             VALUES(?,?,?,?)
             ON CONFLICT(role_name) DO UPDATE SET
             role_id=excluded.role_id,policy_name=excluded.policy_name,
             policy_id=excluded.policy_id",
            (&role.name, &role.id, policy.key, policy.id),
        )?)?;
    }
    role.boundary = arn.into();
    sync(tx, role)?;
    ensure(get(tx, &role.name)? == *role)
}

pub(super) fn delete(tx: &Transaction<'_>, role: &Role) -> Result<()> {
    let name = &role.name;
    if has_links(tx, name)? {
        return Err(rules::Error::new(
            "DeleteConflict",
            "Remove the role's inline and attached policies before deleting it.",
        )
        .into());
    }
    if has_profiles(tx, name)? {
        return Err(rules::Error::new(
            "DeleteConflict",
            "Remove the role from instance profiles before deleting it.",
        )
        .into());
    }
    let n = tx.query_row(
        "SELECT count(*) FROM identity_policies WHERE name=?",
        [name],
        |r| r.get::<_, i64>(0),
    )?;
    ensure(tx.execute("DELETE FROM identity_policies WHERE name=?", [name])? == n as usize)?;
    let mut retired = role.clone();
    if !role.boundary.is_empty() {
        one(tx.execute(
            "DELETE FROM aws_iam_role_boundaries WHERE role_name=? AND role_id=?",
            (name, &role.id),
        )?)?;
        retired.boundary.clear();
    }
    one(tx.execute(
        "UPDATE aws_iam_roles SET deleted=1 WHERE name=? AND role_id=? AND deleted=0",
        (name, &role.id),
    )?)?;
    ensure(read(tx, name, true)? == retired)?;
    empty(tx, name)
}
