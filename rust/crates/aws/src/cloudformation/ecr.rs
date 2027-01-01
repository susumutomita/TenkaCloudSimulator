//! A stack creates, names and deletes image repositories. Its images are
//! pushed through the registry and keep the repository unless it declares
//! EmptyOnDelete.
//! https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-ecr-repository.html
use super::{
    Error, Result, internal,
    records::{Record, Resource},
    store::{authorize, conflict, namespace},
    vpc::flag,
};
use rusqlite::{Connection, Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::ecr::{self, Declared, Deletion, Kept};
use tenka_sim_core::{Host, policy::Snapshot};
use time::OffsetDateTime;

pub(super) const KIND: &str = "AWS::ECR::Repository";
const ACCOUNT: &str = "000000000000";
const SEQUENCE: &str = "sequence";

/// Translate the properties to a CreateRepository request.
fn read(record: &Record, key: &str, p: &Value, now: OffsetDateTime) -> Result<Declared> {
    let mut input = json!({});
    for (name, value) in p.as_object().into_iter().flatten() {
        match name.as_str() {
            "RepositoryName" => input["repositoryName"] = value.clone(),
            "ImageTagMutability" => input["imageTagMutability"] = value.clone(),
            "Tags" => input["tags"] = value.clone(),
            "EmptyOnDelete" => {
                flag(p, name, false)?;
            }
            "ImageScanningConfiguration" => {
                let scan = value
                    .as_object()
                    .filter(|o| o.len() == 1 && o.contains_key("ScanOnPush"))
                    .and_then(|_| flag(value, "ScanOnPush", false).ok())
                    .ok_or_else(|| {
                        Error::validation("ImageScanningConfiguration supports only ScanOnPush")
                    })?;
                input["imageScanningConfiguration"] = json!({"scanOnPush":scan});
            }
            _ => {
                return Err(Error::validation(format!(
                    "unsupported repository property {name}"
                )));
            }
        }
    }
    if p.get("RepositoryName").is_none() {
        input["repositoryName"] = Value::String(super::generated_name(record, key));
    }
    ecr::prepare(&record.region, ACCOUNT, &input, now).map_err(|e| Error::validation(e.to_string()))
}

pub(super) fn compile(
    record: &Record,
    key: &str,
    p: &Value,
    attrs: &mut BTreeMap<String, String>,
) -> Result<String> {
    let declared = read(record, key, p, OffsetDateTime::UNIX_EPOCH)
        .map_err(|e| Error::validation(format!("{key}: {}", e.1)))?;
    attrs.insert(format!("{key}.Arn"), declared.arn().into());
    attrs.insert(format!("{key}.RepositoryUri"), declared.uri().into());
    Ok(declared.name().into())
}

pub(super) fn permissions(
    policy: &Snapshot,
    record: &Record,
    r: &Resource,
    deleting: bool,
) -> Result<()> {
    let declared = read(
        record,
        &r.logical_id,
        &r.properties,
        OffsetDateTime::UNIX_EPOCH,
    )?;
    if deleting {
        return authorize(policy, "ecr:DeleteRepository", declared.arn());
    }
    declared.authorize(|action, arn| authorize(policy, action, arn))
}

pub(super) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    stack: &mut Record,
    index: usize,
) -> Result<()> {
    let r = &stack.resources[index];
    let now =
        OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos()).map_err(|_| internal())?;
    let declared = read(stack, &r.logical_id, &r.properties, now)?;
    if declared.name() != r.physical_id {
        return Err(Error::validation(format!(
            "The name of {} differs from the planned one.",
            r.logical_id
        )));
    }
    tx.execute(
        "INSERT INTO aws_cfn_ownership(namespace,kind,physical_id,stack_id) VALUES(?,?,?,?)",
        params![namespace(stack, r), r.kind, r.physical_id, stack.id],
    )
    .map_err(|e| conflict(e, &format!("{} already belongs to a stack.", r.physical_id)))?;
    let sequence = declared
        .create(tx)
        .map_err(|e| Error::validation(format!("{}: {e}", r.logical_id)))?;
    stack.resources[index].state_parts = BTreeMap::from([(SEQUENCE.into(), sequence.to_string())]);
    Ok(())
}

fn deletion<'a>(stack: &'a Record, r: &'a Resource) -> Result<Deletion<'a>> {
    Ok(Deletion {
        region: &stack.region,
        account: ACCOUNT,
        name: &r.physical_id,
        sequence: r.state_parts.get(SEQUENCE).map_or("", String::as_str),
        empty_on_delete: flag(&r.properties, "EmptyOnDelete", false)?,
    })
}

fn kept(r: &Resource, reason: Kept) -> Error {
    match reason {
        Kept::Images(message) => Error::validation(format!(
            "{}: {message}. Delete them, or declare EmptyOnDelete.",
            r.logical_id
        )),
        Kept::Replaced | Kept::Store => internal(),
    }
}

/// Refuse before the stack stops its virtual machine, which no rollback of
/// the database starts again.
pub(super) fn check(db: &Connection, stack: &Record) -> Result<()> {
    for r in stack.resources.iter().filter(|r| r.kind == KIND) {
        deletion(stack, r)?.check(db).map_err(|why| kept(r, why))?;
    }
    Ok(())
}

pub(super) fn remove(tx: &Transaction<'_>, stack: &Record, r: &Resource) -> Result<()> {
    deletion(stack, r)?.delete(tx).map_err(|why| kept(r, why))
}

pub(super) fn removed(tx: &Transaction<'_>, stack: &Record, r: &Resource) -> Result<()> {
    let gone = deletion(stack, r)?.gone(tx).map_err(|_| internal())?;
    gone.then_some(()).ok_or_else(internal)
}

#[cfg(test)]
mod tests;
