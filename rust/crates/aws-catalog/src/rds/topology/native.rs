use super::Refs;
use crate::store::{Error, Result};
use rusqlite::Transaction;
use std::{collections::BTreeSet, net::IpAddr};
mod network;
use network::Resource;

// netip.ParsePrefix accepts host bits. The primary VPC and subnet prefixes
// must be masked; EC2VPCBlocks only parses the added prefixes.
fn prefix(raw: &str) -> Option<(IpAddr, u32)> {
    let (addr, n) = raw.split_once('/')?;
    let ip = addr.parse::<IpAddr>().ok()?;
    let bits = n.parse::<u32>().ok()?;
    (n == bits.to_string() && bits <= if ip.is_ipv4() { 32 } else { 128 }).then_some((ip, bits))
}

fn ipv4(raw: &str) -> Option<(u32, u32)> {
    let (IpAddr::V4(ip), bits) = prefix(raw)? else {
        return None;
    };
    let addr = u32::from(ip);
    (addr.trailing_zeros() >= 32 - bits).then_some((addr, bits))
}

fn blocks(
    tx: &Transaction<'_>,
    region: &str,
    vpc: &str,
    primary: (u32, u32),
) -> Result<Vec<(u32, u32)>> {
    let mut blocks = vec![primary];
    let mut stmt=tx.prepare("SELECT id,vpc,subnet,block FROM aws_ec2_cidr_blocks WHERE region=? AND vpc=? AND subnet='' ORDER BY seq")?;
    let mut rows = stmt.query([region, vpc])?;
    while let Some(row) = rows.next()? {
        for i in 0..3 {
            row.get::<_, String>(i)?;
        }
        let block: String = row.get(3)?;
        let (ip, bits) = prefix(&block).ok_or(Error::Invalid("a stored CIDR block is damaged"))?;
        if let IpAddr::V4(ip) = ip {
            blocks.push((u32::from(ip), bits));
        }
    }
    Ok(blocks)
}

fn read(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Resource> {
    let (raw,kind,owner,revision)=tx.query_row(
        "SELECT document,kind,stack_id,revision FROM aws_ec2_network_resources WHERE region=? AND id=?",
        [region,id],|r|Ok((r.get::<_,String>(0)?,r.get::<_,String>(1)?,r.get::<_,String>(2)?,r.get::<_,i64>(3)?))
    )?;
    network::decode(&raw, region, id, &kind, &owner, revision)
}

fn isolated(tx: &Transaction<'_>, region: &str, owner: &str, vpc: &str) -> Result<bool> {
    let mut stmt=tx.prepare("SELECT id FROM aws_ec2_network_resources WHERE region=? AND stack_id=? ORDER BY id LIMIT 1001")?;
    let ids = stmt
        .query_map([region, owner], |r| r.get::<_, String>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    if ids.len() > 1000 {
        return Err(Error::Invalid("network quota invariant"));
    }
    // Read the whole owner set first. Corrupt later rows take precedence
    // over an otherwise modeled refusal for an earlier public route.
    let mut isolated = true;
    for id in ids {
        let r = read(tx, region, &id)?;
        if r.vpc == vpc
            && (r.kind == "AWS::EC2::VPCGatewayAttachment"
                || r.kind == "AWS::EC2::Route" && r.route_enabled)
        {
            isolated = false;
        }
    }
    Ok(isolated)
}

pub(super) fn check(tx: &Transaction<'_>, refs: &Refs) -> Result<bool> {
    if !(2..=20).contains(&refs.subnet_ids.len())
        || !(1..=5).contains(&refs.security_group_ids.len())
    {
        return Ok(false);
    }
    let region = &refs.region;
    let mut subnets: Vec<Resource> = Vec::new();
    let mut zones = BTreeSet::new();
    let mut seen = BTreeSet::new();
    for id in &refs.subnet_ids {
        let r = read(tx, region, id)?;
        if r.kind != "AWS::EC2::Subnet"
            || r.owner.is_empty()
            || r.vpc.is_empty()
            || r.public_ip
            || r.revision <= 0
            || !seen.insert(id)
            || !r
                .zone
                .strip_prefix(region)
                .is_some_and(|zone| matches!(zone.as_bytes(), [b'a'..=b'z']))
            || subnets
                .first()
                .is_some_and(|first| first.owner != r.owner || first.vpc != r.vpc)
        {
            return Ok(false);
        }
        zones.insert(r.zone.clone());
        subnets.push(r);
    }
    if zones.len() < 2 {
        return Ok(false);
    }
    let owner = &subnets[0].owner;
    let vpc = &subnets[0].vpc;
    let network = read(tx, region, vpc)?;
    if network.kind != "AWS::EC2::VPC" || network.owner != *owner || network.revision <= 0 {
        return Ok(false);
    }
    let Some(space) = ipv4(&network.cidr) else {
        return Ok(false);
    };
    let blocks = blocks(tx, region, vpc, space)?;
    for subnet in &subnets {
        let Some((addr, n)) = ipv4(&subnet.cidr) else {
            return Ok(false);
        };
        if !blocks
            .iter()
            .any(|&(base, bits)| bits <= n && (base ^ addr).leading_zeros() >= bits)
        {
            return Ok(false);
        }
    }
    for id in &refs.security_group_ids {
        let r = read(tx, region, id)?;
        if r.kind != "AWS::EC2::SecurityGroup"
            || r.owner != *owner
            || r.vpc != *vpc
            || r.revision <= 0
            || !seen.insert(id)
        {
            return Ok(false);
        }
    }
    isolated(tx, region, owner, vpc)
}
