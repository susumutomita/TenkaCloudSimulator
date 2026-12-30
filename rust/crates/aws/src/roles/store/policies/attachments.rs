use super::*;
use std::collections::BTreeMap;

// Never rebind an authorization decision to a later role with the same name.
fn current(tx: &Transaction<'_>, name: &str, expected: &str) -> Result<Role> {
    let role = super::super::get(tx, name)?;
    ensure(rules::role_name(&role.name) && rules::generation(&role.id, "AROA"))?;
    if expected.is_empty() {
        return Err(rules::Error::new(
            "InvalidInput",
            "Use one nonempty expected role incarnation.",
        )
        .into());
    }
    if role.id != expected {
        return Err(
            rules::Error::missing("The preauthorized role incarnation no longer exists.").into(),
        );
    }
    Ok(role)
}

// The same policy may be both attached and used as a boundary. Updating a
// default must refresh each role once, including boundary-only consumers.
pub(super) fn sync_all(tx: &Transaction<'_>, p: &Policy) -> Result<()> {
    let roles=tx.prepare("SELECT role_name,role_id FROM aws_iam_role_managed_policies WHERE policy_name=?1 AND policy_id=?2
        UNION SELECT role_name,role_id FROM aws_iam_role_boundaries WHERE policy_name=?1 AND policy_id=?2 ORDER BY role_name COLLATE NOCASE")?
        .query_map((&p.key,&p.id),|r|Ok((r.get::<_,String>(0)?,r.get::<_,String>(1)?)))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    for (name, id) in roles {
        let role = super::super::get(tx, &name)?;
        ensure(
            rules::role_name(&role.name) && rules::generation(&role.id, "AROA") && role.id == id,
        )?;
        sync(tx, &role)?;
    }
    Ok(())
}

pub fn attached(
    tx: &Transaction<'_>,
    role: &Role,
    after: &str,
    limit: usize,
) -> Result<Vec<Policy>> {
    let builtin_marker = guard::builtin_marker(after);
    guard::page(after, limit, true, builtin_marker)?;
    let role = current(tx, &role.name, &role.id)?;
    let after = after.to_ascii_lowercase();
    // Validate the entire set first, including entries outside this page.
    managed::attached(tx, &role)?
        .into_iter()
        .filter(|r| r.key.to_ascii_lowercase() > after)
        .take(limit)
        .map(|r| get(tx, &rules::boundary_arn(&r.key)))
        .collect()
}

impl Record {
    // Only the reference count is expected to change on either side of
    // attachment. The complete version history remains independently owned.
    fn without_count(mut self) -> Self {
        self.policy.attachments = 0;
        self
    }
}
fn records(tx: &Transaction<'_>, refs: &[managed::Reference]) -> Result<BTreeMap<String, Record>> {
    refs.iter()
        .map(|r| {
            let arn = rules::boundary_arn(&r.key);
            let record = read(tx, &arn).map_err(|_| failure())?;
            ensure(record.policy.id == r.id && record.policy.key == r.key)?;
            Ok((arn, record.without_count()))
        })
        .collect()
}

pub fn attachment(tx: &Transaction<'_>, role: &Role, arn: &str, attach: bool) -> Result<()> {
    let role = current(tx, &role.name, &role.id)?;
    let target = read(tx, arn)?.without_count();
    let before = frame(tx, &role)?;
    let mut expected = records(tx, &before.attached)?;
    let exists = expected
        .get(arn)
        .is_some_and(|r| r.policy.id == target.policy.id);
    if exists == attach {
        return Ok(());
    }
    let p = &target.policy;
    let edge = (&role.name, &role.id, &p.key, &p.id);
    if attach {
        let count = tx.query_row(
            "SELECT count(*) FROM aws_iam_role_managed_policies",
            [],
            |r| r.get(0),
        )?;
        guard::attachment_capacity(expected.len(), count)?;
        one(tx.execute("INSERT INTO aws_iam_role_managed_policies(role_name,role_id,policy_name,policy_id) VALUES(?,?,?,?)",edge)?)?;
    } else {
        one(tx.execute("DELETE FROM aws_iam_role_managed_policies WHERE role_name=? AND role_id=? AND policy_name=? AND policy_id=?",edge)?)?;
        expected.remove(arn);
    }
    sync(tx, &role)?;
    ensure(super::super::get(tx, &role.name)? == role)?;
    let after = frame(tx, &role)?;
    ensure(before.inline == after.inline)?;
    let mut observed = records(tx, &after.attached)?;
    if attach {
        ensure(observed.remove(arn).as_ref() == Some(&target))?
    }
    ensure(expected == observed)?;
    ensure(read(tx, arn)?.without_count() == target)
}
