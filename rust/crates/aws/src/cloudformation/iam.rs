//! Stack resource identities and authorization in the caller's policy snapshot.
use super::{
    Error, Result, internal,
    records::{Record, Resource},
    store::authorize,
};
use rusqlite::{Transaction, params};
use tenka_sim_core::policy::Snapshot;
pub(super) const PROFILE: &str = "AWS::IAM::InstanceProfile";
pub(super) const ROLE: &str = "AWS::IAM::Role";
pub(super) const POLICY: &str = "AWS::IAM::ManagedPolicy";

pub(super) fn attribute(kind: &str, name: &str) -> (&'static str, String) {
    match kind {
        PROFILE => (
            "Arn",
            format!("arn:aws:iam::000000000000:instance-profile/{name}"),
        ),
        POLICY => ("PolicyArn", name.into()),
        _ => ("Arn", format!("arn:aws:iam::000000000000:role/{name}")),
    }
}

pub(super) fn permissions(policy: &Snapshot, r: &Resource, deleting: bool) -> Result<()> {
    let arn = attribute(&r.kind, &r.physical_id).1;
    let has = |key: &str| {
        r.properties[key]
            .as_array()
            .is_some_and(|values| !values.is_empty())
    };
    let require = |create: &str, delete: &str| {
        authorize(policy, if deleting { delete } else { create }, &arn)
    };
    match r.kind.as_str() {
        PROFILE => {
            let marker = r.native_iam.as_ref().ok_or_else(internal)?;
            let role = marker["RoleName"].as_str().unwrap_or_default();
            if !deleting && !role.is_empty() {
                authorize(policy, "iam:PassRole", &attribute(ROLE, role).1)?;
            }
            require("iam:CreateInstanceProfile", "iam:DeleteInstanceProfile")?;
            if !role.is_empty() {
                require(
                    "iam:AddRoleToInstanceProfile",
                    "iam:RemoveRoleFromInstanceProfile",
                )?;
            }
        }
        POLICY => require("iam:CreatePolicy", "iam:DeletePolicy")?,
        ROLE => {
            if r.native_iam.is_none() && deleting {
                authorize(policy, "iam:DeleteRolePolicy", &arn)?;
            }
            require("iam:CreateRole", "iam:DeleteRole")?;
            if r.native_iam.is_none() {
                if !deleting {
                    authorize(policy, "iam:PutRolePolicy", &arn)?;
                }
            } else if has("Policies") {
                require("iam:PutRolePolicy", "iam:DeleteRolePolicy")?;
            }
            if has("ManagedPolicyArns") {
                require("iam:AttachRolePolicy", "iam:DetachRolePolicy")?;
            }
            if !deleting && has("Tags") {
                authorize(policy, "iam:TagRole", &arn)?;
            }
        }
        _ => return Err(internal()),
    }
    Ok(())
}

pub(super) fn claim(tx: &Transaction<'_>, record: &Record, r: &Resource) -> Result<()> {
    let reserved:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_cfn_ownership WHERE kind=? AND lower(physical_id)=lower(?) AND stack_id<>?)",params![r.kind,r.physical_id,record.id],|row|row.get(0))?;
    if reserved {
        return Err(Error(
            "EntityAlreadyExists",
            "The IAM name is reserved by a stack, including drifted resources.".into(),
        ));
    }
    if tx.execute(
        "INSERT INTO aws_cfn_ownership VALUES(?,?,?,?)",
        params![
            super::store::namespace(record, r),
            r.kind,
            r.physical_id,
            record.id
        ],
    )? != 1
    {
        return Err(internal());
    }
    Ok(())
}
pub(super) fn acknowledge(tx: &Transaction<'_>, stack: &Record, document: &str) -> Result<()> {
    let mut checked = false;
    for r in stack.resources.iter().filter(|r| r.native_iam.is_some()) {
        if !checked {
            let saved: String = tx.query_row(
                "SELECT document FROM aws_cfn_stacks WHERE id=?",
                [&stack.id],
                |row| row.get(0),
            )?;
            if saved != document {
                return Err(internal());
            }
            checked = true;
        }
        let count:i64=tx.query_row("SELECT count(*) FROM aws_cfn_ownership WHERE namespace=? AND kind=? AND physical_id=? AND stack_id=?",params![super::store::namespace(stack,r),r.kind,r.physical_id,stack.id],|row|row.get(0))?;
        if count != 1 {
            return Err(internal());
        }
    }
    Ok(())
}
pub(super) fn check_legacy(tx: &Transaction<'_>, name: &str) -> Result<()> {
    let reserved:i64=tx.query_row("SELECT (SELECT count(*) FROM aws_iam_roles WHERE name=?)+(SELECT count(*) FROM identity_policies WHERE lower(name)=lower(?))",[name,name],|row|row.get(0))?;
    if reserved != 0 {
        return Err(Error(
            "AlreadyExistsException",
            "Role name belongs to a native or existing local identity.".into(),
        ));
    }
    Ok(())
}
pub(super) fn delete_legacy(tx: &Transaction<'_>, name: &str) -> Result<()> {
    if tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_iam_roles WHERE name=?)",
        [name],
        |row| row.get::<_, bool>(0),
    )? {
        return Err(Error::validation(
            "Legacy stack cleanup cannot adopt native IAM ownership.",
        ));
    }
    tx.execute("DELETE FROM identity_policies WHERE name=?", [name])?;
    Ok(())
}
