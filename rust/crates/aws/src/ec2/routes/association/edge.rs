//! The gateway inventory verifies the regional attachment graph before
//! association. The catalog owns these rows, unlike subnet associations.
use super::*;
use crate::ec2::gateway;
use std::net::{IpAddr, Ipv4Addr};

fn prefix(raw: &str) -> Option<(u32, u8)> {
    let (ip, width) = raw.split_once('/')?;
    let n = width.parse::<u8>().ok()?;
    if n > 32 || n.to_string() != width {
        return None;
    }
    Some((u32::from(ip.parse::<Ipv4Addr>().ok()?), n))
}
fn blocks(tx: &Transaction<'_>, table: &Network) -> Result<Vec<(u32, u8)>> {
    let vpc = store::load(tx, &table.region, &table.vpc_id)?;
    let mut out = vec![prefix(&vpc.cidr).ok_or_else(Failure::internal)?];
    let mut query = tx.prepare(
        "SELECT block FROM aws_ec2_cidr_blocks
        WHERE region=? AND vpc=? AND subnet='' ORDER BY seq",
    )?;
    for raw in query.query_map([&table.region, &table.vpc_id], |r| r.get::<_, String>(0))? {
        let raw = raw?;
        if let Some(v) = prefix(&raw) {
            out.push(v);
            continue;
        }
        let (ip, bits) = raw.split_once('/').ok_or_else(Failure::internal)?;
        if !ip.parse::<IpAddr>().is_ok_and(|v| v.is_ipv6())
            || !bits
                .parse::<u8>()
                .is_ok_and(|n| n <= 128 && n.to_string() == bits)
        {
            return Err(Failure::internal());
        }
    }
    Ok(out)
}

fn routes_allowed(tx: &Transaction<'_>, table: &Network, native: &[Network]) -> Result<bool> {
    let blocks = blocks(tx, table)?;
    let keys = [&table.region, &table.id];
    let propagation: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_ec2_route_propagation
                   WHERE region=? AND route_table=?)",
        keys,
        |row| row.get(0),
    )?;
    if propagation || native.iter().any(|r| r.route_table_id == table.id) {
        return Ok(false);
    }
    let mut query = tx.prepare(
        "SELECT destination,gateway FROM aws_ec2_gateway_routes
               WHERE region=? AND route_table=? ORDER BY destination",
    )?;
    let mut rows = query.query(keys)?;
    while let Some(row) = rows.next()? {
        let target: String = row.get(1)?;
        let Some((ip, n)) = prefix(&row.get::<_, String>(0)?) else {
            return Ok(false);
        };
        if !target.starts_with("vpce-")
            || !blocks
                .iter()
                .any(|&(base, m)| m <= n && (base ^ ip).leading_zeros() >= u32::from(m))
        {
            return Ok(false);
        }
    }
    Ok(true)
}

pub(super) fn associate(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    table: &str,
    gateway: &str,
) -> Result<String> {
    let table = mutation::read(tx, region, table)?;
    let (links, routes) = gateway::graph(tx, region)?;
    if !store::read(tx, region, gateway)?
        .is_some_and(|g| g.kind == gateway::KIND && g.stack_id == NATIVE)
    {
        return Err(Failure::invalid(
            "InvalidInternetGatewayID.NotFound",
            "No internet gateway with that ID exists in this region.",
        ));
    }
    if !links
        .iter()
        .any(|link| link.gateway_id == gateway && link.vpc_id == table.vpc_id)
    {
        return Err(Failure::invalid(
            "Gateway.NotAttached",
            "The internet gateway is not attached to the VPC of the route table.",
        ));
    }
    let existing: Option<(String, String)> = tx
        .query_row(
            "SELECT route_table,id FROM aws_ec2_edge_associations
        WHERE region=? AND gateway=?",
            [region, gateway],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?;
    if let Some((target, id)) = existing {
        if target == table.id {
            return Ok(id);
        }
        return Err(Failure::invalid(
            "Resource.AlreadyAssociated",
            "This internet gateway already has a different route table association.",
        ));
    }
    if !routes_allowed(tx, &table, &routes)? {
        return Err(invalid(
            "A route table for an internet gateway has only routes from subnets of the VPC to firewall endpoints, and no route propagation.",
        ));
    }
    let id = format!(
        "rtbassoc-{}",
        &tenka_sim_core::id::random_hex::<9>(host).map_err(|_| Failure::internal())?[..17]
    );
    persistence::unclaimed(tx, region, &id)?;
    if tx.execute(
        "INSERT INTO aws_ec2_edge_associations(region,gateway,route_table,vpc,id)
        VALUES(?,?,?,?,?)",
        params![region, gateway, table.id, table.vpc_id, id],
    )? != 1
    {
        return Err(Failure::internal());
    }
    Ok(id)
}
