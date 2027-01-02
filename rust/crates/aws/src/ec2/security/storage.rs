use super::*;
use crate::ec2::tags::pair;
pub(super) struct Group {
    pub network: Network,
    pub name: String,
    pub rules: Vec<catalog::Rule>,
}
pub(super) fn owner(
    tx: &Transaction<'_>,
    region: &str,
    kind: &str,
    id: &str,
) -> Result<Option<String>> {
    Ok(tx
        .query_row(
            "SELECT stack_id FROM aws_cfn_ownership WHERE namespace=? AND kind=? AND physical_id=?",
            params![format!("ec2-network:{region}"), kind, id],
            |r| r.get(0),
        )
        .optional()?)
}
fn parent(tx: &Transaction<'_>, region: &str, id: &str) -> Result<()> {
    let v = store::read(tx, region, id)?
        .filter(|v| v.kind == VPC)
        .ok_or_else(|| {
            Failure::invalid(
                "InvalidVpcID.NotFound",
                "The parent VPC does not exist in this region.",
            )
        })?;
    if v.stack_id != NATIVE {
        return Err(Failure::invalid(
            "UnsupportedOperation",
            "Only EC2-managed VPCs can own a native security group.",
        ));
    }
    // store::read validated the canonical IPv4 prefix of this native VPC.
    require(owner(tx, region, VPC, id)?.is_none())
}
pub(super) fn load(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Group> {
    let row = store::read(tx, region, id)?;
    let named: Option<(String, String)> = tx
        .query_row(
            "SELECT vpc_id,name FROM aws_ec2_native_security_groups WHERE region=? AND id=?",
            [region, id],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?;
    let Some(g) = row.filter(|v| v.kind == KIND) else {
        require(named.is_none())?;
        return Err(Failure::invalid(
            "InvalidGroup.NotFound",
            "The security group does not exist in this region.",
        ));
    };
    if g.stack_id != NATIVE {
        require(named.is_none())?;
        return Err(Failure::invalid(
            "UnsupportedOperation",
            "This security group is managed by CloudFormation; make changes through its stack.",
        ));
    }
    let (vpc, name) = named.ok_or_else(Failure::internal)?;
    require(
        query::valid_id(id, true)
            && vpc == g.vpc_id
            && query::valid_id(&vpc, false)
            && query::check_name(&name).is_ok()
            && !name.ends_with(' ')
            && query::valid_text(&g.description)
            && g.subnet_id.is_empty()
            && g.gateway_id.is_empty()
            && g.route_table_id.is_empty()
            && g.cidr.is_empty()
            && g.availability_zone.is_empty()
            && !g.dns_hostnames
            && !g.dns_support
            && !g.public_ip
            && !g.route_enabled
            && g.ingress.as_ref().is_none_or(Vec::is_empty)
            && g.revision == 1
            && g.tags
                .as_ref()
                .is_none_or(|t| t.len() <= 50 && t.iter().all(|(k, v)| pair(k, v))),
    )?;
    parent(tx, region, &vpc).map_err(|_| Failure::internal())?;
    require(owner(tx, region, KIND, id)?.is_none())?;
    Ok(Group {
        network: g,
        name,
        rules: catalog::rules(tx, region, id)?,
    })
}

pub(super) fn create(tx: &Transaction<'_>, g: &Network, name: &str) -> Result<()> {
    parent(tx, &g.region, &g.vpc_id)?;
    let duplicate:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_ec2_native_security_groups WHERE region=? AND vpc_id=? AND name=?)",
        params![g.region,g.vpc_id,name],|r|r.get(0))?;
    if duplicate {
        return Err(Failure::invalid(
            "InvalidGroup.Duplicate",
            "A security group with this name already exists in the parent VPC.",
        ));
    }
    if tx.query_row("SELECT count(*) FROM aws_ec2_network_resources", [], |r| {
        r.get::<_, i64>(0)
    })? >= LIMIT as i64
    {
        return Err(Failure::invalid(
            "SecurityGroupLimitExceeded",
            "The local network resource bound has been reached.",
        ));
    }
    store::write(tx, g, true)?;
    require(
        tx.execute(
            "INSERT INTO aws_ec2_native_security_groups(region,id,vpc_id,name) VALUES(?,?,?,?)",
            params![g.region, g.id, g.vpc_id, name],
        )? == 1,
    )?;
    let saved = load(tx, &g.region, &g.id)?;
    require(
        saved.name == name
            && saved.network.vpc_id == g.vpc_id
            && saved.network.description == g.description
            && saved.network.tags.unwrap_or_default() == g.tags.clone().unwrap_or_default()
            && saved.rules.is_empty(),
    )
}

pub(super) fn delete(tx: &Transaction<'_>, region: &str, id: &str) -> Result<()> {
    let group = load(tx, region, id)?;
    let used: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_elb_placement_refs WHERE region=? AND resource_id=?)",
        [region, id],
        |r| r.get(0),
    )?;
    if used {
        return Err(Failure::invalid(
            "DependencyViolation",
            "A load balancer still uses this security group.",
        ));
    }
    let reference: Option<String> = tx
        .query_row(
            "SELECT owner FROM aws_ec2_endpoint_refs WHERE region=? AND resource_id=? LIMIT 1",
            [region, id],
            |r| r.get(0),
        )
        .optional()?;
    if let Some(reference) = reference {
        let short = reference.rsplit('/').next().unwrap_or_default();
        return Err(Failure::invalid(
            "DependencyViolation",
            &format!("{short} still uses {id}."),
        ));
    }
    catalog::drop_rules(tx, &group.rules)?;
    let g = group.network;
    require(
        tx.execute(
            "DELETE FROM aws_ec2_native_security_groups WHERE region=? AND id=? AND vpc_id=?",
            [region, id, &g.vpc_id],
        )? == 1,
    )?;
    require(tx.execute("DELETE FROM aws_ec2_network_resources WHERE region=? AND id=? AND stack_id=? AND kind=? AND revision=?",params![region,id,NATIVE,KIND,g.revision])?==1)?;
    require(store::read(tx,region,id)?.is_none()&&!tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_ec2_native_security_groups WHERE region=? AND id=?)",[region,id],|r|r.get::<_,bool>(0))?)
}
