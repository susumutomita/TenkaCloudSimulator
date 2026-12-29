//! CloudFormation log groups share the transaction that claims the name.
//! The stack store checks the global group limit before creating the claim.
use super::{
    Error, Result, internal,
    records::{Record, Resource},
    store::authorize,
};
use rusqlite::Transaction;
use serde_json::Value;
use tenka_sim_core::{Host, policy::Snapshot};

use tenka_sim_rules::logs::valid_group as valid;

fn retention(props: &Value) -> std::result::Result<Option<i64>, &'static str> {
    let Some(raw) = props.get("RetentionInDays") else {
        return Ok(None);
    };
    let days = match raw {
        Value::String(s) => s.parse::<i64>().ok(),
        Value::Number(n) => n.as_i64(),
        _ => None,
    }
    .ok_or("RetentionInDays must be a whole number")?;
    tenka_sim_rules::logs::store::retention(days)?;
    Ok(Some(days))
}

pub(super) fn compile(record: &Record, key: &str, props: &Value) -> Result<String> {
    let invalid = |message: &str| Error::validation(format!("{key}: {message}"));
    if let Some(fields) = props.as_object() {
        for field in fields.keys() {
            if !matches!(
                field.as_str(),
                "LogGroupName" | "LogGroupClass" | "RetentionInDays"
            ) {
                return Err(invalid(&format!("unsupported log group property {field}")));
            }
        }
    }
    if props.get("LogGroupClass").is_some_and(|v| v != "STANDARD") {
        return Err(invalid("only the log group class STANDARD is supported"));
    }
    retention(props).map_err(invalid)?;
    if let Some(raw) = props.get("LogGroupName") {
        return raw
            .as_str()
            .filter(|name| valid(name))
            .map(String::from)
            .ok_or_else(|| invalid("invalid LogGroupName"));
    }
    let hash = crate::sdk::digest_text(format!("{}\0{key}", record.id).as_bytes());
    Ok(format!("{}-{key}-{}", record.name, &hash[..12]))
}

/// The policy target has no wildcard. Fn::GetAtt adds ":*" to this ARN.
pub(super) fn arn(region: &str, name: &str) -> String {
    format!("arn:aws:logs:{region}:000000000000:log-group:{name}")
}

pub(super) fn permissions(
    policy: &Snapshot,
    record: &Record,
    r: &Resource,
    deleting: bool,
) -> Result<()> {
    let target = arn(&record.region, &r.physical_id);
    if deleting {
        return authorize(policy, "logs:DeleteLogGroup", &target);
    }
    authorize(policy, "logs:CreateLogGroup", &target)?;
    if r.properties.get("RetentionInDays").is_some() {
        authorize(policy, "logs:PutRetentionPolicy", &target)?;
    }
    Ok(())
}

fn rejected() -> Error {
    Error(
        "AlreadyExistsException",
        "A resource already exists or its creation was rejected.".into(),
    )
}

fn exists(tx: &Transaction<'_>, record: &Record, r: &Resource) -> Result<bool> {
    Ok(tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_logs_groups WHERE region=? AND name=?)",
        (&record.region, &r.physical_id),
        |row| row.get(0),
    )?)
}

pub(super) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    record: &Record,
    r: &Resource,
) -> Result<()> {
    let days = retention(&r.properties).map_err(|_| internal())?;
    let (region, name) = (record.region.as_str(), r.physical_id.as_str());
    let failure = |e: crate::logs::Error| {
        if e.0 == "ServiceUnavailableException" {
            internal()
        } else {
            rejected()
        }
    };
    if !tenka_sim_rules::aws::REGIONS.contains(&region) {
        return Err(rejected());
    }
    crate::logs::store::create_group(tx, host, region, name).map_err(failure)?;
    if days.is_some() {
        crate::logs::store::set_retention(tx, region, name, days).map_err(failure)?;
    }
    Ok(())
}

pub(super) fn delete(tx: &Transaction<'_>, record: &Record, r: &Resource) -> Result<()> {
    tx.execute(
        "DELETE FROM aws_logs_groups WHERE region=? AND name=?",
        (&record.region, &r.physical_id),
    )?;
    Ok(())
}

pub(super) fn removed(tx: &Transaction<'_>, record: &Record, r: &Resource) -> Result<()> {
    if exists(tx, record, r)? {
        return Err(internal());
    }
    Ok(())
}

#[cfg(test)]
mod tests;
