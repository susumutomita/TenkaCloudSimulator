//! Secondary CIDRs and deletion dependencies are owned by catalog tables.
use super::*;
use std::net::Ipv6Addr;
pub(super) fn v6(s: &str) -> Option<(u128, u8)> {
    let (a, b) = s.split_once('/')?;
    let ip = a.parse::<Ipv6Addr>().ok()?;
    let n = b.parse::<u8>().ok()?;
    if n > 128 || n.to_string() != b {
        return None;
    }
    Some((u128::from(ip), n))
}

pub(super) fn associate(
    tx: &Transaction<'_>,
    host: &dyn Host,
    v: &Network,
    text: &str,
) -> Result<(String, String)> {
    let Some((ip, n)) = v6(text).filter(|(x, n)| {
        (44..=64).contains(n) && n % 4 == 0 && Ipv6Addr::from(*x).to_ipv4_mapped().is_none()
    }) else {
        return Err(Failure::invalid(
            "InvalidSubnet.Range",
            "Ipv6CidrBlock must be an IPv6 range from /44 to /64 in steps of 4.",
        ));
    };
    let ip = ip & (u128::MAX << (128 - n));
    let block = format!("{}/{n}", Ipv6Addr::from(ip));
    let mut inside = false;
    for b in store::catalog::blocks(tx, &v.region)? {
        if b.vpc != v.vpc_id {
            continue;
        }
        if b.subnet == v.id {
            return Err(Failure::invalid(
                "ResourceLimitExceeded",
                "A subnet has only one IPv6 CIDR block.",
            ));
        }
        if b.ipv4 {
            continue;
        }
        let (other, m) = v6(&b.block).ok_or_else(Failure::internal)?;
        let bits = m.min(n);
        let overlap = bits == 0 || (ip ^ other) >> (128 - bits) == 0;
        if b.subnet.is_empty() {
            inside |= m <= n && overlap;
        } else if overlap {
            return Err(Failure::invalid(
                "InvalidSubnet.Conflict",
                &format!("The CIDR '{block}' conflicts with another subnet."),
            ));
        }
    }
    if !inside {
        return Err(Failure::invalid(
            "InvalidSubnet.Range",
            &format!("The CIDR '{block}' is not inside an IPv6 CIDR block of the VPC."),
        ));
    }
    let id = format!(
        "subnet-cidr-assoc-{}",
        &id::random_hex::<9>(host).map_err(|_| Failure::internal())?[..17]
    );
    require(
        tx.execute(
            "INSERT INTO aws_ec2_cidr_blocks(region,id,vpc,subnet,block) VALUES(?,?,?,?,?)",
            params![v.region, id, v.vpc_id, v.id, block],
        )? == 1,
    )?;
    Ok((id, block))
}

pub(super) fn release(tx: &Transaction<'_>, v: &Network) -> Result<()> {
    let id = &v.id;
    let args = [&v.region, id];
    let dependent: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1
             FROM aws_ec2_network_resources
             WHERE region=?1 AND id<>?2
             AND json_extract(document,'$.SubnetID')=?2
        UNION ALL SELECT 1
             FROM aws_elb_placement_refs
             WHERE region=?1 AND resource_id=?2)",
        args,
        |r| r.get(0),
    )?;
    if dependent {
        return Err(Failure::invalid(
            "DependencyViolation",
            "The subnet still has a network dependency.",
        ));
    }
    let attached: Option<String> = tx
        .query_row(
            "SELECT id
             FROM aws_catalog_resources
             WHERE service='ec2' AND region=?1
             AND kind='transitGatewayAttachment'
             AND EXISTS(SELECT 1 FROM json_each(document,'$.SubnetIds')
             WHERE value=?2)
             ORDER BY seq LIMIT 1",
            args,
            |r| r.get(0),
        )
        .optional()?;
    let attached = match attached {
        Some(id) => Some(id),
        None => tx
            .query_row(
                "SELECT json_extract(document,'$.EndpointIds.'||?2) AS endpoint
             FROM aws_catalog_resources
             WHERE service='network-firewall' AND region=?1
             AND kind='firewall'
             AND json_extract(document,'$.VpcId')=?3 AND endpoint<>''
             AND EXISTS(SELECT 1 FROM json_each(document,'$.SubnetMappings')
             WHERE json_extract(value,'$.SubnetId')=?2)
             ORDER BY seq LIMIT 1",
                [&v.region, id, &v.vpc_id],
                |r| r.get(0),
            )
            .optional()?,
    };
    if let Some(a) = attached {
        return Err(Failure::invalid(
            "DependencyViolation",
            &format!("The subnet '{id}' has dependencies and cannot be deleted: {a} uses it."),
        ));
    }
    let owner: Option<String> = tx
        .query_row(
            "SELECT owner FROM aws_ec2_endpoint_refs WHERE region=? AND resource_id=? LIMIT 1",
            args,
            |r| r.get(0),
        )
        .optional()?;
    if let Some(owner) = owner {
        let who = owner.rsplit('/').next().unwrap_or_default();
        return Err(Failure::invalid(
            "DependencyViolation",
            &format!("{who} still uses {id}."),
        ));
    }
    let reservation: Option<(String, String)> = tx
        .query_row(
            "SELECT id,json_extract(document,'$.Cidr')
             FROM aws_catalog_resources
             WHERE service='ec2' AND region=?
             AND kind='subnetCidrReservation'
             AND json_extract(document,'$.SubnetId')=?
             ORDER BY seq LIMIT 1",
            args,
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?;
    if let Some((reservation, cidr)) = reservation {
        require(prefix(&cidr).is_some() || v6(&cidr).is_some())?;
        return Err(Failure::invalid(
            "DependencyViolation",
            &format!("The subnet '{id}' has the CIDR reservation {reservation}."),
        ));
    }
    tx.execute(
        "DELETE FROM aws_ec2_cidr_blocks WHERE region=?1 AND (vpc=?2 OR subnet=?2)",
        args,
    )?;
    tx.execute(
        "DELETE FROM aws_ec2_vpc_dhcp_options WHERE region=? AND vpc=?",
        args,
    )?;
    Ok(())
}
