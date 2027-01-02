use super::*;
use rusqlite::Transaction;
use tenka_sim_core::{clock, id};

fn check(ok: bool) -> Result<()> {
    ok.then_some(()).ok_or_else(failure)
}

pub(in crate::iam::roles) fn native(role: &Role) -> Result<()> {
    check(
        rules::role_name(&role.name)
            && rules::generation(&role.id, "AROA")
            && (3600..=43200).contains(&role.duration)
            && document::trust(&role.trust).is_ok(),
    )
}

pub(in crate::iam::roles) fn read(tx: &Transaction<'_>, name: &str) -> Result<Option<Profile>> {
    read_with_errors(tx, name)
}

pub(in crate::iam::roles) fn read_with_errors<E>(
    tx: &Transaction<'_>,
    name: &str,
) -> std::result::Result<Option<Profile>, E>
where
    E: From<rusqlite::Error> + From<crate::roles::Error>,
{
    let Some((name, id, created, deleted)) = tx
        .query_row(
            "SELECT name, profile_id, created, deleted FROM aws_iam_instance_profiles WHERE name=?",
            [name],
            |r| {
                Ok((
                    r.get::<_, String>(0)?,
                    r.get::<_, String>(1)?,
                    r.get::<_, String>(2)?,
                    r.get::<_, i64>(3)?,
                ))
            },
        )
        .optional()?
    else {
        return Ok(None);
    };
    check(rules::inline_name(&name) && rules::generation(&id, "AIPA") && matches!(deleted, 0 | 1))?;
    let created = OffsetDateTime::parse(&created, &Rfc3339)
        .map_err(|_| failure())?
        .format(&Rfc3339)
        .map_err(|_| failure())?;
    let member=tx.query_row("SELECT profile_name,profile_id,role_name,role_id FROM aws_iam_instance_profile_roles WHERE profile_name=?",[&name],|r|Ok((r.get::<_,String>(0)?,r.get::<_,String>(1)?,r.get::<_,String>(2)?,r.get::<_,String>(3)?))).optional()?;
    let role = if let Some((pn, pid, rn, rid)) = member {
        check(deleted == 0 && pn == name && pid == id)?;
        let role = get(tx, &rn).map_err(|_| failure())?;
        native(&role)?;
        check(role.name == rn && role.id == rid)?;
        Some(role)
    } else {
        None
    };
    Ok(Some(Profile {
        name,
        id,
        created,
        deleted: deleted == 1,
        role,
    }))
}

fn table(tx: &Transaction<'_>, name: &str) -> Result<bool> {
    Ok(tx
        .prepare("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?")?
        .exists([name])?)
}

pub(in crate::iam::roles) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    name: &str,
    old: Option<&Profile>,
) -> Result<Profile> {
    create_for_stack(tx, host, name, old, "")
}

pub(in crate::iam::roles) fn create_for_stack(
    tx: &Transaction<'_>,
    host: &dyn Host,
    name: &str,
    old: Option<&Profile>,
    stack_id: &str,
) -> Result<Profile> {
    let random = id::random_hex::<16>(host).map_err(|_| failure())?;
    if table(tx,"aws_cfn_ownership")? && tx.prepare("SELECT 1 FROM aws_cfn_ownership WHERE kind='AWS::IAM::InstanceProfile' AND lower(physical_id)=lower(?) AND stack_id<>?")?.exists((name,stack_id))?{
 return Err(rules::Error::new("EntityAlreadyExists","The IAM name is reserved by a stack, including drifted resources.").into());
 }
    if old.is_some_and(|p| !p.deleted) {
        return Err(rules::Error::new(
            "EntityAlreadyExists",
            "The instance profile already exists.",
        )
        .into());
    }
    if old.is_none()
        && tx.query_row("SELECT count(*) FROM aws_iam_instance_profiles", [], |r| {
            r.get::<_, i64>(0)
        })? >= 1000
    {
        return Err(rules::Error::limit(
            "Local active and retired instance profile names are limited to 1000.",
        )
        .into());
    }
    let p = Profile {
        name: name.into(),
        id: format!("AIPA{}", random[..16].to_ascii_uppercase()),
        created: clock::timestamp(host).map_err(|_| failure())?,
        deleted: false,
        role: None,
    };
    store::one(tx.execute("INSERT INTO aws_iam_instance_profiles(name,profile_id,created,deleted) VALUES(?,?,?,0)
 ON CONFLICT(name) DO UPDATE SET name=excluded.name,profile_id=excluded.profile_id,created=excluded.created,deleted=0 WHERE aws_iam_instance_profiles.deleted=1",(&p.name,&p.id,&p.created))?)?;
    check(read(tx, name)?.as_ref() == Some(&p))?;
    Ok(p)
}

// A pending launch or a VM that has not drained still owns this generation.
fn unattached(tx: &Transaction<'_>, p: &Profile) -> Result<()> {
    if table(tx, "aws_ec2_vm_nic_launches")? {
        check(!tx.prepare("SELECT 1 FROM aws_ec2_vm_nic_launches v WHERE v.profile_name=? AND v.profile_id=?
 AND NOT EXISTS(SELECT 1 FROM aws_ec2_guest_attachments a WHERE a.account=v.account AND a.region=v.region AND a.instance=v.instance AND a.state='locally_drained')")?.exists((&p.name,&p.id))?)?;
    }
    if table(tx,"aws_ec2_guest_attachments")?
        && tx.prepare("SELECT 1 FROM aws_ec2_guest_attachments WHERE profile_name=? AND profile_id=? AND state<>'locally_drained'")?.exists((&p.name,&p.id))? {
        return Err(rules::Error::new("DeleteConflict","Guest attachment must be sealed and drained before profile mutation.").into());
    }
    Ok(())
}

pub(in crate::iam::roles) fn change(
    tx: &Transaction<'_>,
    mut p: Profile,
    action: &str,
    role: Option<Role>,
) -> Result<()> {
    if let Some(role) = role {
        native(&role)?;
        unattached(tx, &p)?;
        let add = action == "AddRoleToInstanceProfile";
        rules::profiles::membership(add, p.role.as_ref().map(|r| r.id.as_str()), &role.id)?;
        let sql = if add {
            "INSERT INTO aws_iam_instance_profile_roles(profile_name,profile_id,role_name,role_id) VALUES(?,?,?,?)"
        } else {
            "DELETE FROM aws_iam_instance_profile_roles WHERE profile_name=? AND profile_id=? AND role_name=? AND role_id=?"
        };
        store::one(tx.execute(sql, (&p.name, &p.id, &role.name, &role.id))?)?;
        p.role = add.then_some(role);
    } else {
        check(action == "DeleteInstanceProfile")?;
        unattached(tx, &p)?;
        if p.role.is_some() {
            return Err(rules::Error::new(
                "DeleteConflict",
                "Remove the role before deleting the instance profile.",
            )
            .into());
        }
        store::one(tx.execute("UPDATE aws_iam_instance_profiles SET deleted=1 WHERE name=? AND profile_id=? AND deleted=0",(&p.name,&p.id))?)?;
        p.deleted = true;
    }
    check(read(tx, &p.name)?.as_ref() == Some(&p))
}
