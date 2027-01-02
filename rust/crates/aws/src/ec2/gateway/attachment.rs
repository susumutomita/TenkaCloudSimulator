//! Configuration-only link changes (ec2_internet_gateway_attachment_store.go).
//! Re-read the regional projection and both endpoints in the same transaction.
use super::{
    Declarations, Failure, KIND, LINK, NATIVE, Network, Result, Transaction, internal, inventory,
    missing, store,
};

pub(super) mod routes;
pub(in crate::ec2) fn pair(
    tx: &Transaction<'_>,
    region: &str,
    gateway: &str,
    vpc: &str,
) -> Result<(Network, Network)> {
    let gateway = store::read(tx, region, gateway)?
        .filter(|r| r.kind == KIND)
        .ok_or_else(missing)?;
    if gateway.stack_id != NATIVE {
        return Err(Failure::invalid(
            "UnsupportedOperation",
            "CloudFormation owns this internet gateway; change its attachment through the stack.",
        ));
    }
    let vpc = store::read(tx, region, vpc)?
        .filter(|r| r.kind == store::VPC)
        .ok_or_else(|| {
            Failure::invalid(
                "InvalidVpcID.NotFound",
                "The VPC does not exist in this region.",
            )
        })?;
    if vpc.stack_id != NATIVE {
        return Err(Failure::invalid(
            "UnsupportedOperation",
            "CloudFormation owns this VPC; change its attachment through the stack.",
        ));
    }
    Ok((gateway, vpc))
}

// EC2MappedAddress uses the first matching Elastic IP in catalog insertion order.
fn mapped(tx: &Transaction<'_>, region: &str, vpc: &str) -> Result<Option<String>> {
    let mut stmt = tx.prepare(
        "SELECT document FROM aws_catalog_resources WHERE service='ec2'
         AND region=? AND kind='elasticIp' ORDER BY seq",
    )?;
    let addresses = stmt
        .query_map([region], |r| r.get::<_, String>(0))?
        .map(|doc| {
            serde_json::from_str::<serde_json::Map<String, serde_json::Value>>(&doc?)
                .map_err(|_| internal())
        })
        .collect::<Result<Vec<_>>>()?;
    for item in addresses {
        let Some(id) = item
            .get("NetworkInterfaceId")
            .and_then(|v| v.as_str())
            .filter(|s| !s.is_empty())
        else {
            continue;
        };
        let doc: String = tx.query_row(
            "SELECT document FROM aws_catalog_resources WHERE service='ec2'
             AND region=? AND kind='networkInterface' AND parent='' AND id=? ORDER BY seq LIMIT 1",
            [region, id],
            |r| r.get(0),
        )?;
        let row: serde_json::Map<String, serde_json::Value> =
            serde_json::from_str(&doc).map_err(|_| internal())?;
        if row.get("VpcId").and_then(|v| v.as_str()) == Some(vpc) {
            return Ok(item
                .get("PublicIp")
                .and_then(|v| v.as_str())
                .filter(|s| !s.is_empty())
                .map(String::from));
        }
    }
    Ok(None)
}

fn detach(tx: &Transaction<'_>, region: &str, id: &str, gateway: &str, vpc: &str) -> Result<()> {
    if inventory::referenced(tx, region, gateway, id)? {
        return Err(Failure::invalid(
            "DependencyViolation",
            "The attachment still has a route or a route table association; it was not detached.",
        ));
    }
    if let Some(ip) = mapped(tx, region, vpc)? {
        return Err(Failure::invalid(
            "DependencyViolation",
            &format!(
                "Network {vpc} has the mapped public address {ip}. Unmap it before detaching the gateway."
            ),
        ));
    }
    let n = tx.execute(
        "DELETE FROM aws_ec2_network_resources
         WHERE region=? AND id=? AND stack_id=? AND kind=? AND revision=1",
        [region, id, NATIVE, LINK],
    )?;
    if n != 1 || store::read(tx, region, id)?.is_some() {
        return Err(internal());
    }
    Ok(())
}

pub(super) fn change(
    tx: &Transaction<'_>,
    region: &str,
    gateway: &str,
    vpc: &str,
    attach: bool,
) -> Result<()> {
    let (gw, parent) = pair(tx, region, gateway, vpc)?;
    let before = inventory::read(tx, region)?;
    if !inventory::vpc_shape(&parent) {
        return Err(internal());
    }
    let declared = Declarations::new(tx, region)?;
    declared.unclaimed(tx, region, vpc)?;
    let id = format!("igwattach-{}", &gateway[4..]);
    declared.unclaimed(tx, region, &id)?;
    let linked = |r: &super::Gateway| r.id == gateway && r.vpc.as_deref() == Some(vpc);
    let occupied =
        |r: &super::Gateway| (r.id == gateway && r.vpc.is_some()) || r.vpc.as_deref() == Some(vpc);
    if attach {
        if before.iter().any(occupied) {
            return Err(Failure::invalid(
                "Resource.AlreadyAssociated",
                "The internet gateway or VPC is already attached.",
            ));
        }
        if tx.query_row("SELECT count(*) FROM aws_ec2_network_resources", [], |r| {
            r.get::<_, i64>(0)
        })? >= 1000
        {
            return Err(Failure::invalid(
                "ResourceLimitExceeded",
                "The local network resource bound was reached.",
            ));
        }
        let row = Network::gateway_link(id, region.into(), gateway.into(), vpc.into());
        store::write(tx, &row, true)?;
    } else {
        if !before.iter().any(linked) {
            return Err(Failure::invalid(
                "Gateway.NotAttached",
                "The internet gateway is not attached to that VPC.",
            ));
        }
        detach(tx, region, &id, gateway, vpc)?;
    }
    let (now, current) = pair(tx, region, gateway, vpc).map_err(|_| internal())?;
    if current.revision != parent.revision
        || current.cidr != parent.cidr
        || now.tags.unwrap_or_default() != gw.tags.unwrap_or_default()
    {
        return Err(internal());
    }
    let after = inventory::read(tx, region)?;
    if !inventory::vpc_shape(&current) {
        return Err(internal());
    }
    Declarations::new(tx, region)?.unclaimed(tx, region, vpc)?;
    if attach {
        if !after.iter().any(linked) {
            return Err(internal());
        }
    } else if after.iter().any(occupied) || inventory::referenced(tx, region, gateway, "")? {
        return Err(internal());
    }
    Ok(())
}
