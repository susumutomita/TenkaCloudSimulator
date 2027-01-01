//! Terminal statements on the local catalog. Only integer literals are evaluated.
//! Request text is data and never passed to a database as a command.
use rusqlite::{OptionalExtension, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    raw::{Fault, Raw},
    references::{Error, Result},
    store,
    value::{Canonical, Failure},
};
use tenka_sim_rules::aws::redshift_data as rules;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

mod input;
mod read;
#[cfg(test)]
mod tests;
mod write;

pub const CHECKS: &[&str] = &[
    "redshift-data.ExecuteStatement.check",
    "redshift-data.ListStatements.check",
];
pub const HANDLERS: &[&str] = &[
    "redshift-data.ExecuteStatement.handle",
    "redshift-data.ListStatements.handle",
    "redshift-data.DescribeStatement.handle",
    "redshift-data.GetStatementResult.handle",
    "redshift-data.CancelStatement.handle",
];
#[cfg(test)]
const HOUR: i64 = 3_600_000;
type Input = BTreeMap<String, Canonical>;
fn field<'a>(v: &'a Fields, key: &str) -> &'a str {
    get(v, key).unwrap_or_default()
}
fn get<'a>(v: &'a Fields, key: &str) -> Option<&'a str> {
    match v.get(key) {
        Some(Raw::String(s)) => Some(s),
        _ => None,
    }
}
fn invalid(message: impl Into<String>) -> Failure {
    Fault::invalid(message).into()
}
fn missing(id: &str, message: String) -> Error {
    Failure {
        fault: Fault {
            kind: "notfound".into(),
            message,
        },
        code: Some("ResourceNotFoundException".into()),
        fields: Fields::from([("ResourceId".into(), Raw::String(id.into()))]),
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
pub fn check(id: &str, v: &Fields) -> std::result::Result<(), Failure> {
    match id {
        "redshift-data.ExecuteStatement.check" => input::execute(v),
        "redshift-data.ListStatements.check" => rules::check_list(
            v.contains_key("ClusterIdentifier"),
            v.contains_key("WorkgroupName"),
            v.get("RoleLevel") == Some(&Raw::Bool(false)),
        )
        .map_err(invalid),
        _ => Err(internal()),
    }
}
pub fn serve(q: &mut Lookup, input: &Input, key: &[u8; 32]) -> Result<Fields> {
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
    let v = tenka_sim_aws_catalog::raw::json_object(
        &serde_json::to_vec(&result).map_err(|_| internal())?,
    )
    .map_err(|_| internal())?;
    match tenka_sim_aws_catalog::value::project(model, shape, &Raw::Object(v), 0) {
        Some(Raw::Object(fields)) => Ok(fields),
        _ => Err(internal().into()),
    }
}
