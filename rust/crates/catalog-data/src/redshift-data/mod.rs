//! Terminal statements on the local catalog. Only integer literals are evaluated.
//! Request text is data and never passed to a database as a command.
use rusqlite::{OptionalExtension, params};
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, Input, operator, reply},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{Fault, Raw},
    references::{Error, Result},
    store,
    value::Failure,
};
use tenka_sim_rules::aws::redshift_data as rules;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

mod input;
mod read;
#[cfg(test)]
mod tests;
mod write;

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "redshift-data.ExecuteStatement.check",
        Hook::Check(|v| input::execute(v)),
    ),
    (
        "redshift-data.ListStatements.check",
        Hook::Check(|v| {
            rules::check_list(
                v.contains_key("ClusterIdentifier"),
                v.contains_key("WorkgroupName"),
                v.get("RoleLevel") == Some(&Raw::Bool(false)),
            )
            .map_err(invalid)
        }),
    ),
    ("redshift-data.ExecuteStatement.handle", Hook::Handle(serve)),
    ("redshift-data.ListStatements.handle", Hook::Handle(serve)),
    (
        "redshift-data.DescribeStatement.handle",
        Hook::Handle(serve),
    ),
    (
        "redshift-data.GetStatementResult.handle",
        Hook::Handle(serve),
    ),
    ("redshift-data.CancelStatement.handle", Hook::Handle(serve)),
];
#[cfg(test)]
const HOUR: i64 = 3_600_000;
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
fn serve(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let key = &operator(q).key;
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
    reply(q, &result)
}
