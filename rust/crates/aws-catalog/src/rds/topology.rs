//! Optional validation of explicitly private PostgreSQL metadata. The checks
//! read the current provider's EC2 state inside the RDS write transaction.
//! These references do not grant access to a network or a database.
use super::checks::groups;
use crate::{
    lookup::{Lookup, lookup_path},
    raw::{Fault, Raw},
    references::{Error, Result},
    store::{self, Row, read},
    value::Failure,
};
use rusqlite::Transaction;
mod native;
#[cfg(test)]
mod tests;

#[derive(Debug, PartialEq, Eq)]
pub struct Refs {
    pub region: String,
    pub subnet_ids: Vec<String>,
    pub security_group_ids: Vec<String>,
    pub group_arn: String,
    pub group_seq: i64,
    pub group_generation: i64,
}

pub fn shape(row: &Row) -> bool {
    row.service == "rds"
        && row.kind == "dbInstance"
        && matches!(row.document.get("Engine"), Some(Raw::String(engine)) if engine=="postgres")
        && row.document.get("PubliclyAccessible") == Some(&Raw::Bool(false))
        && !row.document.contains_key("DBClusterIdentifier")
}

fn state(message: &str) -> Error {
    Failure {
        fault: Fault::invalid(message),
        code: Some("InvalidVPCNetworkStateFault".into()),
        fields: Default::default(),
    }
    .into()
}

pub(super) fn ids(
    value: Option<&Raw>,
    key: &str,
    prefix: &str,
    limits: std::ops::RangeInclusive<usize>,
) -> Option<Vec<String>> {
    let Raw::Array(items) = value? else {
        return None;
    };
    if !limits.contains(&items.len()) {
        return None;
    }
    let mut result = Vec::with_capacity(items.len());
    for item in items {
        let Raw::Object(fields) = item else {
            return None;
        };
        let id = fields.get(key)?;
        let Raw::String(s) = id else { return None };
        if !groups::network_id(id, prefix) || result.contains(s) {
            return None;
        }
        result.push(s.clone());
    }
    Some(result)
}

pub fn resolve(tx: &Transaction<'_>, row: &Row) -> Result<Refs> {
    let invalid = || {
        Failure::from(Fault::invalid(
            "Private PostgreSQL metadata requires an explicit existing DB subnet group and one to five distinct VPC security groups.",
        ))
    };
    let Some(Raw::String(name)) = lookup_path(&row.document, "DBSubnetGroup.DBSubnetGroupName")
    else {
        return Err(invalid().into());
    };
    if name == "default" || !groups::name(name, 255, ".:") {
        return Err(invalid().into());
    }
    let security_group_ids = ids(
        row.document.get("VpcSecurityGroups"),
        "VpcSecurityGroupId",
        "sg-",
        1..=5,
    )
    .ok_or_else(invalid)?;
    let stored = match read::find(tx, "rds", &row.region, "dbSubnetGroup", "", name) {
        Ok(r) => r,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(state(
                "The configured private PostgreSQL DB subnet group is not present in this Region.",
            ));
        }
        Err(err) => return Err(err.into()),
    };
    let damaged = || state("The stored private PostgreSQL DB subnet group cannot be resolved.");
    let subnet_ids = ids(
        stored.document.get("Subnets"),
        "SubnetIdentifier",
        "subnet-",
        2..=20,
    )
    .ok_or_else(damaged)?;
    if stored.id != *name || stored.name != *name || stored.seq <= 0 || stored.generation <= 0 {
        return Err(damaged());
    }
    Ok(Refs {
        region: row.region.clone(),
        subnet_ids,
        security_group_ids,
        group_arn: stored.arn,
        group_seq: stored.seq,
        group_generation: stored.generation,
    })
}

pub fn validate(tx: &Transaction<'_>, refs: &Refs) -> Result<()> {
    match native::check(tx, refs) {
        Ok(true) => Ok(()),
        Ok(false) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(state(
                "Private PostgreSQL metadata requires native subnets in at least two Availability Zones and security groups in one isolated VPC of the same owner.",
            ))
        }
        Err(err) => Err(err.into()),
    }
}

fn check(enabled: bool, op: &str, tx: &Transaction<'_>, row: &Row) -> Result<()> {
    if !enabled
        || !shape(row)
        || !matches!(
            op,
            "CreateDBInstance" | "ModifyDBInstance" | "RestoreDBInstanceFromDBSnapshot"
        )
    {
        return Ok(());
    }
    validate(tx, &resolve(tx, row)?)
}

pub fn private_topology(q: &Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, row: &Row) -> Result<()> {
    check(q.rds.validate_topology, q.call.name, tx, row)
}
