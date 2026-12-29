//! CloudFormation IAM writes reuse the native IAM store and run inside
//! the stack transaction, including generation and postcondition checks.
use super::{
    Role, get,
    profiles::{Profile, state},
    store::{self, policies},
};
use crate::{
    cfn::{
        Error, Result,
        records::{Record, Resource},
    },
    parameters::wire::encode,
};
use rusqlite::Transaction;
use serde_json::Value;
use tenka_sim_core::Host;

mod fingerprint;
#[cfg(test)]
mod tests;

const PROFILE: &str = "AWS::IAM::InstanceProfile";
const ROLE: &str = "AWS::IAM::Role";
const POLICY: &str = "AWS::IAM::ManagedPolicy";
const PREFIX: &str = "arn:aws:iam::000000000000:policy/";

fn invalid() -> Error {
    Error(
        "InternalFailure",
        "Simulator stack operation failed.".into(),
    )
}
impl From<super::Error> for Error {
    fn from(e: super::Error) -> Self {
        if e.code == "ServiceFailure" {
            invalid()
        } else {
            Self(e.code, e.message)
        }
    }
}
fn ensure(ok: bool) -> Result<()> {
    ok.then_some(()).ok_or_else(invalid)
}
fn text<'a>(v: &'a Value, k: &str) -> &'a str {
    v[k].as_str().unwrap_or_default()
}
fn items<'a>(v: &'a Value, k: &str) -> &'a [Value] {
    v[k].as_array().map_or(&[], Vec::as_slice)
}
fn marker(r: &Resource) -> Result<&Value> {
    r.native_iam
        .as_ref()
        .filter(|m| m.is_object())
        .ok_or_else(invalid)
}
fn profile(tx: &Transaction<'_>, name: &str) -> Result<Profile> {
    state::read(tx, name)?.ok_or_else(|| {
        Error(
            "NoSuchEntity",
            "The instance profile does not exist.".into(),
        )
    })
}
pub(crate) fn admit(tx: &Transaction<'_>, record: &mut Record) -> Result<()> {
    let mut declared = std::collections::BTreeMap::new();
    for r in &record.resources {
        if r.kind == ROLE {
            declared.insert(
                r.physical_id.to_ascii_lowercase(),
                (r.physical_id.clone(), r.native_iam.is_some()),
            );
        }
    }
    for r in &mut record.resources {
        if r.kind != PROFILE {
            continue;
        }
        let Some(m) = r.native_iam.as_mut() else {
            continue;
        };
        let name = text(m, "RoleName");
        if name.is_empty() {
            continue;
        }
        if let Some((own, native)) = declared.get(&name.to_ascii_lowercase()) {
            if !native || own != name {
                return Err(Error(
                    "ValidationError",
                    "Instance profiles require an exact native role reference.".into(),
                ));
            }
            continue;
        }
        let role = get(tx, name)?;
        state::native(&role)?;
        m["RoleName"] = role.name.into();
        m["RoleID"] = role.id.into();
    }
    Ok(())
}

fn create_role(
    tx: &Transaction<'_>,
    host: &dyn Host,
    name: &str,
    stack_id: &str,
    p: &Value,
) -> Result<String> {
    let duration = match p.get("MaxSessionDuration") {
        None => 3600,
        Some(v) => v
            .as_str()
            .and_then(|s| s.parse().ok())
            .ok_or_else(invalid)?,
    };
    let role = store::create_for_stack(
        tx,
        host,
        name,
        &encode(&p["AssumeRolePolicyDocument"]),
        text(p, "Description"),
        duration,
        stack_id,
    )?;
    let inline = items(p, "Policies");
    for pol in inline {
        store::mutate(
            tx,
            &role,
            text(pol, "PolicyName"),
            Some(&encode(&pol["PolicyDocument"])),
        )?;
    }
    for arn in items(p, "ManagedPolicyArns") {
        policies::attachment(tx, &role, arn.as_str().ok_or_else(invalid)?, true)?;
    }
    fingerprint::requested(tx, &role, p, false)?;
    ensure(get(tx, name)? == role)?;
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM aws_iam_role_policies WHERE role_name=?",
        [name],
        |r| r.get(0),
    )?;
    ensure(count == inline.len() as i64)?;
    for pol in inline {
        let doc: String = tx.query_row(
            "SELECT document FROM aws_iam_role_policies WHERE role_name=? AND name=?",
            (name, text(pol, "PolicyName")),
            |r| r.get(0),
        )?;
        ensure(doc == encode(&pol["PolicyDocument"]))?;
    }
    Ok(role.id)
}

fn member(tx: &Transaction<'_>, m: &Value) -> Result<Role> {
    let name = text(m, "RoleName");
    let role = get(tx, name)?;
    state::native(&role)?;
    let id = text(m, "RoleID");
    ensure(role.name == name && (id.is_empty() || id == role.id))?;
    Ok(role)
}

pub(crate) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    stack_id: &str,
    r: &mut Resource,
) -> Result<()> {
    let name = &r.physical_id;
    let p = &r.properties;
    let m = r
        .native_iam
        .as_mut()
        .filter(|m| m.is_object())
        .ok_or_else(invalid)?;
    let generation = match r.kind.as_str() {
        POLICY => {
            policies::create_for_stack(
                tx,
                host,
                name.strip_prefix(PREFIX).ok_or_else(invalid)?,
                text(p, "Description"),
                &encode(&p["PolicyDocument"]),
                stack_id,
            )?
            .id
        }
        ROLE => create_role(tx, host, name, stack_id, p)?,
        PROFILE => {
            let old = state::read(tx, name)?;
            let profile = state::create_for_stack(tx, host, name, old.as_ref(), stack_id)?;
            let id = profile.id.clone();
            if !text(m, "RoleName").is_empty() {
                let role = member(tx, m)?;
                m["RoleID"] = role.id.clone().into();
                state::change(tx, profile, "AddRoleToInstanceProfile", Some(role))?;
            }
            id
        }
        _ => return Err(invalid()),
    };
    m["Generation"] = generation.into();
    let (meta, saved, _) = fingerprint::read(tx, r)?;
    let m = r.native_iam.as_mut().ok_or_else(invalid)?;
    m["MetadataHash"] = meta.into();
    m["StateHash"] = saved.into();
    Ok(())
}

pub(crate) fn delete(tx: &Transaction<'_>, r: &Resource) -> Result<()> {
    if fingerprint::read(tx, r)?.2 {
        return Ok(());
    }
    let name = &r.physical_id;
    let m = marker(r)?;
    let id = text(m, "Generation");
    match r.kind.as_str() {
        POLICY => policies::delete(tx, name)?,
        PROFILE => {
            if !text(m, "RoleName").is_empty() {
                let role = member(tx, m)?;
                ensure(role.id == text(m, "RoleID"))?;
                state::change(
                    tx,
                    profile(tx, name)?,
                    "RemoveRoleFromInstanceProfile",
                    Some(role),
                )?;
            }
            let p = profile(tx, name)?;
            ensure(p.id == id)?;
            state::change(tx, p, "DeleteInstanceProfile", None)?;
        }
        ROLE => {
            let role = get(tx, name)?;
            ensure(role.id == id)?;
            for pol in items(&r.properties, "Policies") {
                store::mutate(tx, &role, text(pol, "PolicyName"), None)?;
            }
            for arn in items(&r.properties, "ManagedPolicyArns") {
                policies::attachment(tx, &role, arn.as_str().ok_or_else(invalid)?, false)?;
            }
            store::delete(tx, &role)?;
        }
        _ => return Err(invalid()),
    }
    Ok(())
}

pub(crate) fn check(tx: &Transaction<'_>, record: &Record, phase: &str) -> Result<()> {
    for r in &record.resources {
        if r.native_iam.is_none() {
            continue;
        }
        let m = marker(r)?;
        let (meta, saved, deleted) = fingerprint::read(tx, r)?;
        if text(m, "Generation").is_empty()
            || meta != text(m, "MetadataHash")
            || !deleted && saved != text(m, "StateHash")
        {
            return Err(Error(
                "ValidationError",
                "Native IAM stack resource drifted; cleanup refused.".into(),
            ));
        }
        ensure(phase != "created" || !deleted)?;
        if deleted || phase == "deleted" {
            let mut name = r.physical_id.as_str();
            let sql = match r.kind.as_str() {
                ROLE => {
                    "SELECT (SELECT count(*) FROM aws_iam_role_policies WHERE role_name=?1)
 +(SELECT count(*) FROM aws_iam_role_managed_policies WHERE role_name=?1)
 +(SELECT count(*) FROM identity_policies WHERE lower(name)=lower(?1))
 +(SELECT count(*) FROM aws_iam_instance_profile_roles WHERE role_name=?1)"
                }
                POLICY => {
                    name = name.strip_prefix(PREFIX).ok_or_else(invalid)?;
                    "SELECT (SELECT count(*) FROM aws_iam_managed_policy_versions WHERE policy_name=?1)
 +(SELECT count(*) FROM aws_iam_role_managed_policies WHERE policy_name=?1)
 +(SELECT count(*) FROM aws_iam_role_boundaries WHERE policy_name=?1)"
                }
                _ => "SELECT count(*) FROM aws_iam_instance_profile_roles WHERE profile_name=?",
            };
            let children: i64 = tx.query_row(sql, [name], |r| r.get(0))?;
            ensure(deleted && children == 0)?;
        }
    }
    Ok(())
}
