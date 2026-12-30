//! Shared MemoryDB resource identity, clock, pagination and admission rules.
mod acl;
pub(crate) mod checks;
mod cluster;
use crate::{
    dispatch::Fields,
    lookup::Lookup,
    raw::{Fault, Raw},
    references::{Error, Result},
    store::{self, Row, read, write},
    value::Failure,
};
use rusqlite::Connection;
use std::collections::BTreeMap;
#[cfg(test)]
use time::OffsetDateTime;

fn text<'a>(doc: &'a Fields, key: &str) -> &'a str {
    match doc.get(key) {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}
fn strings(value: Option<&Raw>) -> Vec<String> {
    match value {
        Some(Raw::Array(values)) => values
            .iter()
            .map(|v| match v {
                Raw::String(s) => s.clone(),
                _ => String::new(),
            })
            .collect(),
        _ => vec![],
    }
}
fn now(q: &Lookup) -> i64 {
    q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64
}
fn arn(q: &Lookup, kind: &str, name: &str) -> String {
    format!(
        "arn:aws:memorydb:{}:{}:{kind}/{name}",
        q.call.region, q.env.account
    )
}
fn row(db: &Connection, q: &Lookup, kind: &str, name: &str) -> Result<Option<Row>> {
    match read::find_by(db, "memorydb", &q.call.region, kind, "", name, "name") {
        Ok(found) => Ok(Some(found)),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        Err(e) => Err(e.into()),
    }
}
fn page(q: &Lookup, scope: &str) -> Result<(usize, i64, bool)> {
    let limit = match q.input.get("MaxResults") {
        Some(Raw::Number(n)) => n
            .parse::<usize>()
            .ok()
            .filter(|n| *n > 0)
            .ok_or_else(|| invalid("MaxResults must be at least 1."))?
            .min(100),
        _ => 100,
    };
    let Some(Raw::String(given)) = q.input.get("NextToken") else {
        return Ok((limit, 0, false));
    };
    let after = store::page::page_after(given, q.call.name, &q.call.region, scope)
        .ok_or_else(|| invalid("The NextToken does not belong to this request."))?;
    Ok((limit, after, true))
}
fn token(q: &Lookup, scope: &str, last: i64) -> String {
    store::page::page_token(q.call.name, &q.call.region, scope, last)
}
fn project(q: &Lookup, value: Fields) -> Result<Fields> {
    let model = q.call.service.model();
    let shape = model.operations[q.call.name]
        .output
        .as_deref()
        .ok_or_else(crate::authorize::internal)?;
    match crate::value::project(model, shape, &Raw::Object(value), 0) {
        Some(Raw::Object(v)) => Ok(v),
        _ => Err(crate::authorize::internal().into()),
    }
}
fn fault(kind: &str, code: &str, msg: impl Into<String>) -> Error {
    Failure {
        fault: Fault {
            kind: kind.into(),
            message: msg.into(),
        },
        code: Some(code.into()),
        fields: Fields::new(),
    }
    .into()
}
fn invalid(msg: impl Into<String>) -> Error {
    fault("validation", "InvalidParameterValueException", msg)
}
fn combination(msg: impl Into<String>) -> Error {
    fault("validation", "InvalidParameterCombinationException", msg)
}
fn unsupported(member: &str) -> Error {
    fault(
        "unsupported",
        "InvalidParameterValueException",
        format!("{member} is not supported by the simulator."),
    )
}
fn valid_name(what: &str, name: &str) -> Result<()> {
    if name.len() <= 40
        && name.as_bytes().first().is_some_and(u8::is_ascii_alphabetic)
        && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
        && !name.contains("--")
        && !name.ends_with('-')
    {
        return Ok(());
    }
    Err(invalid(format!(
        "{what} must be 1 to 40 letters, digits or hyphens, begin with a letter, and neither contain two consecutive hyphens nor end with a hyphen."
    )))
}
fn tags(q: &Lookup) -> Result<BTreeMap<String, String>> {
    checks::tag_rule(q.input)?;
    let tags = q
        .input
        .get("Tags")
        .map(|v| crate::tags::tags_from(q.call.service.model(), "TagList", v))
        .unwrap_or_default();
    if tags.len() > 50 {
        return Err(fault(
            "tags",
            "TagQuotaPerResourceExceeded",
            "At most 50 tags are supported per resource.",
        ));
    }
    Ok(tags)
}
fn tag_on_create(q: &mut Lookup, arn: &str, tags: &BTreeMap<String, String>) -> Result<()> {
    if !tags.is_empty() {
        q.auth.action("memorydb:TagResource", arn)?
    }
    Ok(())
}
fn endpoint(q: &Lookup, row: &Row) -> Option<u16> {
    let id = crate::elasticache::lifecycle::port_id(row);
    q.call
        .request
        .extensions()
        .get::<crate::ports::Directory>()?
        .endpoints
        .read()
        .ok()?
        .iter()
        .find(|v| v.id == id)
        .map(|v| v.number)
}

pub(crate) const SITES: &[&str] = &[
    "memorydb.ports",
    "memorydb.DeleteParameterGroup.checkInUse",
    "memorydb.DeleteSubnetGroup.checkInUse",
    "memorydb.DescribeUsers.handle",
    "memorydb.DeleteUser.handle",
    "memorydb.CreateACL.handle",
    "memorydb.DescribeACLs.handle",
    "memorydb.UpdateACL.handle",
    "memorydb.DeleteACL.handle",
    "memorydb.CreateCluster.handle",
    "memorydb.DescribeClusters.handle",
    "memorydb.UpdateCluster.handle",
    "memorydb.DeleteCluster.handle",
    "memorydb.ListTags.handle",
];
pub(crate) fn handle(q: &mut Lookup, output: &mut crate::project::Projection) -> Result<Fields> {
    match q.call.name {
        "ListTags" => {
            let target = text(q.input, "ResourceArn");
            if checks::builtin(target)
                && target.contains(&format!(":memorydb:{}:{}:", q.call.region, q.env.account))
            {
                q.auth.authorize(target)?;
                return project(q, Fields::from([("TagList".into(), Raw::Array(vec![]))]));
            }
            Ok(output.list_tags(&crate::tagging::tagged(q)?, q.input)?)
        }
        "CreateCluster" | "DescribeClusters" | "UpdateCluster" | "DeleteCluster" => cluster::run(q),
        "CreateACL" | "DescribeACLs" | "UpdateACL" | "DeleteACL" | "DeleteUser"
        | "DescribeUsers" => acl::run(q),
        _ => Err(crate::authorize::internal().into()),
    }
}

/// A malformed cluster must never acquire a listener.
pub fn targets(db: &Connection) -> store::Result<Vec<crate::elasticache::lifecycle::Endpoint>> {
    Ok(read::list_kind(db, "memorydb", "cluster")?
        .into_iter()
        .filter_map(|row| {
            let info = cluster::of(&row).ok()?;
            Some(crate::elasticache::lifecycle::Endpoint {
                row,
                engine: info.engine,
                version: crate::elasticache::lifecycle::version(&info.engine_version),
                secure: info.tls_enabled,
                cluster: true,
            })
        })
        .collect())
}
