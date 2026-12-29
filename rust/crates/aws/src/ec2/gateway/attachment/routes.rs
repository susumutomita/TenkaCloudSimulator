//! Native IPv4 routes must reference a verified table and a reciprocal
//! gateway link (ec2_native_default_route_store.go).
use super::super::{
    BTreeMap, Declarations, Gateway, NATIVE, Network, Result, Transaction, internal,
    inventory::ROUTE, query::id, store, tags,
};
use crate::parameters::wire::encode;
use std::net::Ipv4Addr;

fn prefix(cidr: &str) -> Option<(u32, u8)> {
    let (raw, n) = cidr.split_once('/')?;
    let ip = raw.parse::<Ipv4Addr>().ok()?;
    let n = n.parse::<u8>().ok()?;
    if n > 32 || u32::from(ip).trailing_zeros() < u32::from(32 - n) || format!("{ip}/{n}") != cidr {
        return None;
    }
    Some((ip.into(), n))
}

pub(in crate::ec2) fn route_id(table: &str, cidr: &str) -> Option<String> {
    let suffix = table.strip_prefix("rtb-")?;
    let (addr, n) = prefix(cidr)?;
    Some(if n == 0 {
        format!("rtbroute-{suffix}")
    } else {
        format!("rtbroute-{suffix}-{addr:08x}-{n:02}")
    })
}

pub(in crate::ec2) fn destination_allowed(cidr: &str, vpc_cidr: &str) -> bool {
    let (Some((ip, n)), Some((parent, m))) = (prefix(cidr), prefix(vpc_cidr)) else {
        return false;
    };
    let overlaps = |other: u32, bits: u8| (ip ^ other).leading_zeros() >= u32::from(n.min(bits));
    n == 0 || (!overlaps(parent, m) && !overlaps(Ipv4Addr::new(169, 254, 168, 0).into(), 22))
}

pub(in crate::ec2::gateway) fn validate(
    tx: &Transaction<'_>,
    declared: &Declarations,
    row: &Network,
    gateways: &BTreeMap<String, Gateway>,
) -> Result<()> {
    if row.kind != ROUTE
        || row.stack_id != NATIVE
        || row.revision != 1
        || !id(&row.route_table_id, "rtb-")
        || route_id(&row.route_table_id, &row.cidr).as_ref() != Some(&row.id)
        || !row.route_enabled
        || !row.subnet_id.is_empty()
        || !row.description.is_empty()
        || !row.availability_zone.is_empty()
        || row.dns_hostnames
        || row.dns_support
        || row.public_ip
        || row.tags.as_ref().is_some_and(|v| !v.is_empty())
        || row.ingress.as_ref().is_some_and(|v| !v.is_empty())
        || gateways.get(&row.gateway_id).and_then(|gw| gw.vpc.as_ref()) != Some(&row.vpc_id)
    {
        return Err(internal());
    }
    let region = &row.region;
    let exact: bool = tx.query_row(
        "SELECT document=? FROM aws_ec2_network_resources
         WHERE region=? AND id=?",
        rusqlite::params![encode(row), region, row.id],
        |r| r.get(0),
    )?;
    if !exact {
        return Err(internal());
    }
    declared.unclaimed(tx, region, &row.id)?;
    let table = store::load(tx, region, &row.route_table_id)?;
    if table.vpc_id != row.vpc_id
        || table
            .tags
            .as_ref()
            .is_some_and(|m| m.iter().any(|(k, v)| !tags::pair(k, v)))
    {
        return Err(internal());
    }
    store::ownership::table(tx, &table, declared)?;
    declared.unclaimed(tx, region, &table.id)?;
    let parent = store::load(tx, region, &row.vpc_id)?;
    store::verify_main(tx, &parent, declared)?;
    if !destination_allowed(&row.cidr, &parent.cidr) {
        return Err(internal());
    }
    Ok(())
}
