//! RDS declarations share the catalog transaction and use the network
//! resources that have already been claimed by this stack.
use super::{
    Error, Result, internal,
    records::{Record, Resource},
    store::{authorize, conflict, namespace},
};
use crate::ec2::store::{Network, read as network};
use rusqlite::{Transaction, params};
use std::{collections::BTreeSet, net::Ipv4Addr};
use tenka_sim_aws_catalog::rds::stack::{self, Placement};
use tenka_sim_core::{Host, policy::Snapshot};
use time::OffsetDateTime;
mod engine;
mod input;
#[cfg(test)]
mod tests;
pub(super) use engine::engine;
#[cfg(all(feature = "python", not(target_family = "wasm")))]
pub(super) use engine::settled;
pub(super) use input::{INSTANCE, check, compile, kind};
fn now(host: &dyn Host) -> Result<OffsetDateTime> {
    OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos()).map_err(|_| internal())
}

pub(super) fn permissions(
    policy: &Snapshot,
    record: &Record,
    r: &Resource,
    deleting: bool,
) -> Result<()> {
    let (declared, _) = input::read(record, &r.logical_id, &r.kind, &r.properties)?;
    if deleting {
        return authorize(
            policy,
            &format!("rds:Delete{}", r.kind.trim_start_matches("AWS::RDS::")),
            declared.arn(),
        );
    }
    declared.authorize(|action, arn| authorize(policy, action, arn))
}

fn subnets<'a>(
    tx: &Transaction,
    record: &Record,
    ids: impl IntoIterator<Item = &'a str>,
) -> Result<Network> {
    let mut first: Option<Network> = None;
    let mut zones = BTreeSet::new();
    for id in ids {
        let subnet=network(tx,&record.region,id).map_err(|_|internal())?.filter(|s|s.kind=="AWS::EC2::Subnet"&&s.stack_id==record.id&&first.as_ref().is_none_or(|n|s.vpc_id==n.vpc_id)).ok_or_else(||Error::validation("The subnets of a DB subnet group of a stack must be declared by the same stack, in one VPC."))?;
        zones.insert(subnet.availability_zone.clone());
        first.get_or_insert(subnet);
    }
    if zones.len() < 2 {
        return Err(Error::validation(
            "A DB subnet group needs subnets in at least two Availability Zones.",
        ));
    }
    first.ok_or_else(internal)
}
fn address(cidr: &str) -> Result<String> {
    let (base, bits) = cidr.split_once('/').ok_or_else(internal)?;
    let base = u32::from(base.parse::<Ipv4Addr>().map_err(|_| internal())?);
    let bits = bits
        .parse::<u32>()
        .ok()
        .filter(|n| *n <= 32)
        .ok_or_else(internal)?;
    let mask = u32::MAX.checked_shl(32 - bits).unwrap_or(0);
    // The instance and ELB use hosts four and five.
    let addr = (base & mask).checked_add(6).ok_or_else(internal)?;
    Ok(Ipv4Addr::from(addr).to_string())
}
fn placement(
    tx: &Transaction,
    record: &Record,
    r: &Resource,
    port: u16,
) -> Result<(String, Placement)> {
    let group = r.properties["DBSubnetGroupName"]
        .as_str()
        .ok_or_else(internal)?;
    let ids = stack::subnets(tx, &record.region, group).map_err(|e| {
        if matches!(
            e.downcast_ref::<rusqlite::Error>(),
            Some(rusqlite::Error::QueryReturnedNoRows)
        ) {
            Error::validation(format!(
                "The DB subnet group of {} does not exist in this Region.",
                r.logical_id
            ))
        } else {
            internal()
        }
    })?;
    let id = r.properties["VPCSecurityGroups"][0]
        .as_str()
        .ok_or_else(internal)?;
    let sg = network(tx, &record.region, id)
        .map_err(|_| internal())?
        .ok_or_else(internal)?;
    let first = subnets(tx, record, ids.iter().map(String::as_str))?;
    if first.vpc_id != sg.vpc_id {
        return Err(Error::validation(
            "The DB subnet group and the security groups of a DB instance must belong to one VPC.",
        ));
    }
    Ok((
        first.availability_zone,
        Placement {
            stack_id: record.id.clone(),
            subnet_id: first.id,
            address: address(&first.cidr)?,
            endpoint: input::endpoint(&record.region, &record.id, &r.physical_id),
            port: i64::from(port),
        },
    ))
}
pub(super) fn create(
    tx: &Transaction,
    host: &dyn Host,
    record: &Record,
    r: &Resource,
) -> Result<()> {
    let (declared, engine) =
        input::read_at(record, &r.logical_id, &r.kind, &r.properties, now(host)?)?;
    if declared.name() != r.physical_id {
        return Err(Error::validation(format!(
            "The name of {} differs from the planned one.",
            r.logical_id
        )));
    }
    let (zone, placed) = if r.kind == INSTANCE {
        placement(tx, record, r, engine.port)?
    } else {
        let ids = r.properties["SubnetIds"].as_array().ok_or_else(internal)?;
        subnets(
            tx,
            record,
            ids.iter().map(|v| v.as_str().unwrap_or_default()),
        )?;
        (
            String::new(),
            Placement {
                stack_id: record.id.clone(),
                ..Placement::default()
            },
        )
    };
    tx.execute(
        "INSERT INTO aws_cfn_ownership(namespace,kind,physical_id,stack_id) VALUES(?,?,?,?)",
        params![namespace(record, r), r.kind, r.physical_id, record.id],
    )
    .map_err(|e| conflict(e, &format!("{} already belongs to a stack.", r.physical_id)))?;
    declared
        .create(tx, &zone, &placed)
        .map_err(|e| Error::validation(format!("{}: {e}", r.logical_id)))
}
pub(super) fn remove(
    tx: &Transaction,
    host: &dyn Host,
    record: &Record,
    r: &Resource,
) -> Result<()> {
    stack::delete(
        tx,
        &record.region,
        input::record_kind(&r.kind),
        &r.physical_id,
        &record.id,
        now(host)?,
    )
    .map_err(|_| internal())
}
pub(super) fn remaining(tx: &Transaction, record: &Record, r: &Resource) -> Result<i64> {
    stack::count(
        tx,
        &record.region,
        input::record_kind(&r.kind),
        &r.physical_id,
        &record.id,
    )
    .map_err(|_| internal())
}
