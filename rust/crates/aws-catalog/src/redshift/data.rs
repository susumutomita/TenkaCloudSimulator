//! Terminal statements on the local catalog. Only integer literals are evaluated.
//! Request text is data and never passed to a database as a command.
use super::{ClusterView, invalid, number, string, text};
use crate::{
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    raw::{Fault, Raw},
    references::{Error, Result},
    store,
    value::{Canonical, Failure},
};
use rusqlite::{OptionalExtension, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

mod input;
pub(super) use input::reserved;
mod read;
#[cfg(test)]
mod tests;
mod write;

pub(crate) const CHECKS: &[&str] = &[
    "redshift-data.ExecuteStatement.check",
    "redshift-data.ListStatements.check",
];
pub(crate) const HANDLERS: &[&str] = &[
    "redshift-data.ExecuteStatement.handle",
    "redshift-data.ListStatements.handle",
    "redshift-data.DescribeStatement.handle",
    "redshift-data.GetStatementResult.handle",
    "redshift-data.CancelStatement.handle",
];
const HOUR: i64 = 3_600_000;
type Input = BTreeMap<String, Canonical>;
fn field<'a>(v: &'a Fields, key: &str) -> &'a str {
    text(v.get(key))
}
fn get<'a>(v: &'a Fields, key: &str) -> Option<&'a str> {
    match v.get(key) {
        Some(Raw::String(s)) => Some(s),
        _ => None,
    }
}
fn missing(id: &str, message: String) -> Error {
    Failure {
        fault: Fault {
            kind: "notfound".into(),
            message,
        },
        code: Some("ResourceNotFoundException".into()),
        fields: Fields::from([("ResourceId".into(), string(id))]),
    }
    .into()
}
fn stamp(ms: i64) -> Result<String> {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000)
        .map_err(|_| internal())?
        .format(&Rfc3339)
        .map_err(|_| internal().into())
}
fn target(out: &mut Value, cluster: &str, user: &str, workgroup: &str) {
    if workgroup.is_empty() {
        out["ClusterIdentifier"] = json!(cluster);
        out["DbUser"] = json!(user);
    } else {
        out["WorkgroupName"] = json!(workgroup);
    }
}
pub(crate) fn check(id: &str, v: &Fields) -> std::result::Result<(), Failure> {
    match id {
        "redshift-data.ExecuteStatement.check" => input::execute(v),
        "redshift-data.ListStatements.check" => {
            if v.contains_key("ClusterIdentifier") && v.contains_key("WorkgroupName") {
                return Err(invalid(
                    "ClusterIdentifier and WorkgroupName can't both be specified.",
                ));
            }
            if v.get("RoleLevel") == Some(&Raw::Bool(false)) {
                return Err(invalid(
                    "RoleLevel false is not supported: the simulator identifies callers without IAM sessions, so every statement belongs to the caller's role.",
                ));
            }
            Ok(())
        }
        _ => Err(internal()),
    }
}
pub(crate) fn serve(q: &mut Lookup, input: &Input, key: &[u8; 32]) -> Result<Fields> {
    let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
    q.auth.pass_roles()?;
    let result = if q.call.name == "ExecuteStatement" {
        write::execute(q, input, now)?
    } else {
        q.auth.authorize("*")?;
        if q.call.name == "ListStatements" {
            read::list(q, input, key, now)?
        } else {
            read::single(q, now)?
        }
    };
    let model = q.call.service.model();
    let shape = model.operations[q.call.name]
        .output
        .as_deref()
        .ok_or_else(internal)?;
    let v = crate::raw::json_object(&serde_json::to_vec(&result).map_err(|_| internal())?)
        .map_err(|_| internal())?;
    match crate::value::project(model, shape, &Raw::Object(v), 0) {
        Some(Raw::Object(fields)) => Ok(fields),
        _ => Err(internal().into()),
    }
}
