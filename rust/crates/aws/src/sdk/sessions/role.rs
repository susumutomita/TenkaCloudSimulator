//! STS also recognizes stacks that store an inline identity policy without
//! creating an IAM role row. Neither IAM GetRole nor service roles use this path.
use crate::{
    cfn::records::Record,
    parameters::wire::encode,
    roles::{self, Role},
};
use rusqlite::{Connection, OptionalExtension};
use serde_json::Value;
use tenka_sim_rules::sdk::s3::Error;

fn duration(value: &Value) -> Option<i64> {
    let seconds = match value {
        Value::String(s) => {
            let n = s.parse::<i64>().ok()?;
            if n.to_string() != *s {
                return None;
            }
            n
        }
        Value::Number(n) => {
            let n = n.as_f64()?;
            if n.fract() != 0.0 {
                return None;
            }
            n as i64
        }
        _ => return None,
    };
    (3600..=43200).contains(&seconds).then_some(seconds)
}

/// The caller holds the read transaction. A native role, including its
/// tombstone, always takes precedence over a stack with the same name.
pub(super) fn resolve(db: &Connection, name: &str) -> Result<Role, Error> {
    let owned: bool = db
        .query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_iam_roles WHERE name=?)",
            [name],
            |r| r.get(0),
        )
        .map_err(|_| Error::State)?;
    if owned {
        return roles::get(db, name).map_err(|e| {
            if e.code == "NoSuchEntity" {
                Error::Key
            } else {
                Error::State
            }
        });
    }
    let (stack, index, id) = stack_role(db, name)?;
    let role = &stack.resources[index];
    let limit = match role.properties.get("MaxSessionDuration") {
        None => 3600,
        Some(value) => duration(value).ok_or(Error::State)?,
    };
    Ok(Role {
        name: name.into(),
        id,
        trust: encode(&role.properties["AssumeRolePolicyDocument"]),
        duration: limit,
        created: stack.created,
        description: String::new(),
        boundary: String::new(),
    })
}

/// Existing sessions follow the current policy of the original generation.
/// Session duration and trust apply only when issuing credentials.
pub(super) fn generation(db: &Connection, name: &str) -> Result<String, Error> {
    let native: Option<(String, String, i64)> = db
        .query_row(
            "SELECT name,role_id,deleted FROM aws_iam_roles WHERE name=?",
            [name],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )
        .optional()
        .map_err(|_| Error::State)?;
    match native {
        Some((stored, id, 0)) if name == stored => Ok(id),
        Some(_) => Err(Error::Key),
        None => stack_role(db, name).map(|(_, _, id)| id),
    }
}

fn stack_role(db: &Connection, name: &str) -> Result<(Record, usize, String), Error> {
    let (raw, id): (String, String) = db
        .query_row(
            "SELECT s.document,s.id FROM aws_cfn_stacks s
 JOIN aws_cfn_ownership o ON o.stack_id=s.id
 JOIN identity_policies i ON i.name=o.physical_id
 WHERE o.kind='AWS::IAM::Role' AND o.physical_id=?",
            [name],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()
        .map_err(|_| Error::State)?
        .ok_or(Error::Key)?;
    let stack: Record = serde_json::from_str(&raw).map_err(|_| Error::State)?;
    if stack.id != id {
        return Err(Error::Key);
    }
    let index = stack
        .resources
        .iter()
        .position(|r| r.kind == "AWS::IAM::Role" && r.physical_id == name)
        .ok_or(Error::Key)?;
    let digest =
        crate::sdk::digest_text(format!("{id}\0{}", stack.resources[index].logical_id).as_bytes());
    Ok((
        stack,
        index,
        format!("AROA{}", digest[..16].to_ascii_uppercase()),
    ))
}
