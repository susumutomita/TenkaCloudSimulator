//! Additional CIDRs and DHCP settings belong to the catalog, outside the
//! VPC document. Never issue an external EC2 request.
use super::*;
use std::net::{IpAddr, Ipv6Addr};
impl Resource {
    pub(super) fn new(row: Network) -> Self {
        let association = ownership::derived(
            "vpc-cidr-assoc-",
            format!("tenkacloud/ec2/vpc-cidr/v1\0{}\0{}", row.region, row.id),
        );
        Self {
            ipv4: vec![(association, row.cidr.clone())],
            ipv6: vec![],
            dhcp_options: "default".into(),
            tags: row.tags.clone().unwrap_or_default(),
            row,
        }
    }
    pub(super) fn assign_ipv6(&mut self, tx: &Transaction<'_>, host: &dyn Host) -> Result<()> {
        let existing = blocks(tx, &self.region)?;
        let mut octets = Ipv6Addr::new(0x2001, 0xdb8, 0, 0, 0, 0, 0, 0).octets();
        for _ in 0..16 {
            host.random(&mut octets[4..7])
                .map_err(|_| Failure::internal())?;
            let block = format!("{}/56", Ipv6Addr::from(octets));
            if existing.iter().any(|b| b.block == block) {
                continue;
            }
            let id = format!(
                "vpc-cidr-assoc-{}",
                &id::random_hex::<9>(host).map_err(|_| Failure::internal())?[..17]
            );
            require(
                tx.execute(
                    "INSERT INTO aws_ec2_cidr_blocks(region,id,vpc,subnet,block)
        VALUES(?,?,?,'',?)",
                    [&self.region, &id, &self.id, &block],
                )? == 1,
            )?;
            self.ipv6.push((id, block));
            return Ok(());
        }
        Err(Failure::internal())
    }
}
pub(in crate::ec2) struct Block {
    pub(in crate::ec2) id: String,
    pub(in crate::ec2) vpc: String,
    pub(in crate::ec2) subnet: String,
    pub(in crate::ec2) block: String,
    pub(in crate::ec2) ipv4: bool,
}
pub(in crate::ec2) fn blocks(tx: &Transaction<'_>, region: &str) -> Result<Vec<Block>> {
    if !present(tx, "aws_ec2_cidr_blocks")? {
        return Ok(Vec::new());
    }
    let mut stmt = tx.prepare(
        "SELECT id,vpc,subnet,block FROM aws_ec2_cidr_blocks WHERE region=? ORDER BY seq",
    )?;
    let mut rows = stmt.query([region])?;
    let mut out = Vec::new();
    while let Some(row) = rows.next()? {
        let raw: String = row.get(3)?;
        let (addr, size) = raw.split_once('/').ok_or_else(Failure::internal)?;
        let ip: IpAddr = addr.parse().map_err(|_| Failure::internal())?;
        let n: u8 = size.parse().map_err(|_| Failure::internal())?;
        require(n <= if ip.is_ipv4() { 32 } else { 128 })?;
        out.push(Block {
            id: row.get(0)?,
            vpc: row.get(1)?,
            subnet: row.get(2)?,
            block: format!("{ip}/{n}"),
            ipv4: ip.is_ipv4(),
        });
    }
    Ok(out)
}
pub(super) fn decorate(tx: &Transaction<'_>, region: &str, vpcs: &mut [Resource]) -> Result<()> {
    let options = if present(tx, "aws_ec2_vpc_dhcp_options")? {
        let mut stmt =
            tx.prepare("SELECT vpc,options FROM aws_ec2_vpc_dhcp_options WHERE region=?")?;
        stmt.query_map([region], |r| {
            Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?))
        })?
        .collect::<rusqlite::Result<BTreeMap<_, _>>>()?
    } else {
        BTreeMap::new()
    };
    let added = blocks(tx, region)?;
    for v in vpcs.iter_mut().filter(|v| v.stack_id == NATIVE) {
        if let Some(opt) = options.get(&v.id).filter(|s| !s.is_empty()) {
            v.dhcp_options.clone_from(opt);
        }
        for b in &added {
            if b.vpc == v.id && b.subnet.is_empty() {
                let list = if b.ipv4 { &mut v.ipv4 } else { &mut v.ipv6 };
                list.push((b.id.clone(), b.block.clone()));
            }
        }
    }
    Ok(())
}
pub(super) fn release(tx: &Transaction<'_>, v: &Network) -> Result<()> {
    let attached: Option<String> = tx
        .query_row(
            "SELECT id FROM aws_catalog_resources WHERE service='ec2' AND region=?1 AND
 ((kind='vpnGateway' AND json_extract(document,'$.VpcAttachments[0].VpcId')=?2)
 OR (kind='transitGatewayAttachment' AND json_extract(document,'$.VpcId')=?2))
 ORDER BY kind='vpnGateway' DESC,seq LIMIT 1",
            [&v.region, &v.id],
            |r| r.get(0),
        )
        .optional()?;
    if let Some(gateway) = attached {
        return Err(Failure::invalid(
            "DependencyViolation",
            &format!(
                "The vpc '{}' has dependencies and cannot be deleted: {gateway} is attached to it.",
                v.id
            ),
        ));
    }
    for table in [
        "aws_ec2_gateway_routes",
        "aws_ec2_route_propagation",
        "aws_ec2_edge_associations",
    ] {
        tx.execute(
            &format!("DELETE FROM {table} WHERE region=? AND route_table=?"),
            [&v.region, &v.main_route_table_id],
        )?;
    }
    tx.execute(
        "DELETE FROM aws_ec2_cidr_blocks WHERE region=? AND (vpc=? OR subnet=?)",
        [&v.region, &v.id, &v.id],
    )?;
    tx.execute(
        "DELETE FROM aws_ec2_vpc_dhcp_options WHERE region=? AND vpc=?",
        [&v.region, &v.id],
    )?;
    Ok(())
}

// Legacy stopped databases can predate individual optional EC2 catalog
// tables. Missing tables contribute no rows. Query errors still propagate.
pub(in crate::ec2) fn present(tx: &Transaction<'_>, name: &str) -> Result<bool> {
    Ok(tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name=? AND type='table')",
        [name],
        |r| r.get(0),
    )?)
}
