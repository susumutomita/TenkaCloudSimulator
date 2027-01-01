//! A repository of a stack is a repository of the catalog, with the checks and the
//! quota of CreateRepository.
//! https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-ecr-repository.html
#[cfg(test)]
mod tests;

use super::{
    Error, Result, internal,
    records::{Record, Resource},
    store::{authorize, conflict, namespace},
    vpc::flag,
};
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    ecr::{Deletion, Refusal, Repository},
    rds::clock,
};
use tenka_sim_core::{Host, policy::Snapshot};
use time::OffsetDateTime;

pub(super) const KIND: &str = "AWS::ECR::Repository";
const ACCOUNT: &str = "000000000000";

fn declared(
    record: &Record,
    key: &str,
    properties: &Value,
    now: OffsetDateTime,
) -> Result<Repository> {
    let mut input = json!({});
    for (name, value) in properties.as_object().into_iter().flatten() {
        match name.as_str() {
            "RepositoryName" => input["repositoryName"] = value.clone(),
            "ImageTagMutability" => input["imageTagMutability"] = value.clone(),
            "Tags" => input["tags"] = value.clone(),
            "EmptyOnDelete" => {
                flag(properties, name, false)?;
            }
            "ImageScanningConfiguration" => {
                let scan = flag(value, "ScanOnPush", false)
                    .ok()
                    .filter(|_| value.as_object().is_some_and(|v| v.len() == 1))
                    .filter(|_| value.get("ScanOnPush").is_some())
                    .ok_or_else(|| {
                        Error::validation("ImageScanningConfiguration supports only ScanOnPush")
                    })?;
                input["imageScanningConfiguration"] = json!({"scanOnPush": scan});
            }
            _ => {
                return Err(Error::validation(format!(
                    "unsupported repository property {name}"
                )));
            }
        }
    }
    if properties.get("RepositoryName").is_none() {
        input["repositoryName"] = record.generated_name(key).into();
    }
    Repository::prepare(&record.region, ACCOUNT, &input, now)
        .map_err(|e| Error::validation(e.to_string()))
}

fn stored(record: &Record, r: &Resource, now: OffsetDateTime) -> Result<Repository> {
    declared(record, &r.logical_id, &r.properties, now)
}

pub(super) fn compile(
    record: &Record,
    key: &str,
    properties: &Value,
    attrs: &mut BTreeMap<String, String>,
) -> Result<String> {
    let repository = declared(record, key, properties, OffsetDateTime::UNIX_EPOCH)
        .map_err(|e| Error::validation(format!("{key}: {}", e.1)))?;
    attrs.insert(format!("{key}.Arn"), repository.arn().into());
    attrs.insert(format!("{key}.RepositoryUri"), repository.uri().into());
    Ok(repository.name().into())
}

pub(super) fn permissions(
    policy: &Snapshot,
    record: &Record,
    r: &Resource,
    deleting: bool,
) -> Result<()> {
    let repository = stored(record, r, OffsetDateTime::UNIX_EPOCH)?;
    if deleting {
        return authorize(policy, "ecr:DeleteRepository", repository.arn());
    }
    repository.authorize(|action, arn| authorize(policy, action, arn))
}

/// Returns what tells this repository from a later one with the same name.
pub(super) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    record: &Record,
    r: &Resource,
) -> Result<BTreeMap<String, String>> {
    let now = OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos());
    let repository = stored(record, r, clock(now.map_err(|_| internal())?))?;
    if repository.name() != r.physical_id {
        return Err(Error::validation(format!(
            "The name of {} differs from the planned one.",
            r.logical_id
        )));
    }
    tx.execute(
        "INSERT INTO aws_cfn_ownership(namespace,kind,physical_id,stack_id) VALUES(?,?,?,?)",
        params![namespace(record, r), r.kind, r.physical_id, record.id],
    )
    .map_err(|e| conflict(e, &format!("{} already belongs to a stack.", r.physical_id)))?;
    let sequence = repository
        .create(tx)
        .map_err(|e| Error::validation(format!("{}: {e}", r.logical_id)))?;
    Ok(BTreeMap::from([("sequence".into(), sequence.to_string())]))
}

fn with_deletion(
    record: &Record,
    r: &Resource,
    run: impl FnOnce(&Deletion<'_>) -> std::result::Result<(), Refusal>,
) -> Result<()> {
    let deletion = Deletion {
        region: &record.region,
        name: &r.physical_id,
        account: ACCOUNT,
        sequence: r.state_parts.get("sequence").map_or("", String::as_str),
        empty_on_delete: flag(&r.properties, "EmptyOnDelete", false)?,
    };
    run(&deletion).map_err(|refusal| match refusal {
        Refusal::NotEmpty(message) => Error::validation(format!(
            "{}: {message}. Delete them, or declare EmptyOnDelete.",
            r.logical_id
        )),
        Refusal::Failed(_) => internal(),
    })
}

/// Stopping a virtual machine cannot be undone with the transaction. So this asks
/// before the machine of the stack stops. A stack with custom resources removes
/// nothing yet with the request.
pub(super) fn check(tx: &Transaction<'_>, record: &Record) -> Result<()> {
    if record.resources.iter().any(|r| r.custom.is_some()) {
        return Ok(());
    }
    let mut repositories = record.resources.iter().filter(|r| r.kind == KIND);
    repositories.try_for_each(|r| with_deletion(record, r, |deletion| deletion.check(tx)))
}

pub(super) fn remove(tx: &Transaction<'_>, record: &Record, r: &Resource) -> Result<()> {
    with_deletion(record, r, |deletion| deletion.delete(tx))
}

pub(super) fn removed(tx: &Transaction<'_>, record: &Record, r: &Resource) -> Result<()> {
    let left: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service='ecr' AND region=? AND kind='repository' AND name=?)",
        [&record.region, &r.physical_id],
        |row| row.get(0),
    )?;
    if left { Err(internal()) } else { Ok(()) }
}
