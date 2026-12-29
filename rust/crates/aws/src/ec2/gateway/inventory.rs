//! Native rows and independent ownership witnesses (ec2_internet_gateway_store.go).
use super::{
    BTreeMap, BTreeSet, Declarations, Failure, Gateway, KIND, NATIVE, Network, Result, Transaction,
    internal, missing, query::id, store, tags,
};

pub(in crate::ec2) const LINK: &str = "AWS::EC2::VPCGatewayAttachment";
pub(super) const ROUTE: &str = "AWS::EC2::Route";

fn empty(r: &Network) -> bool {
    r.revision == 1
        && r.subnet_id.is_empty()
        && r.route_table_id.is_empty()
        && r.cidr.is_empty()
        && r.availability_zone.is_empty()
        && r.description.is_empty()
        && !r.dns_hostnames
        && !r.dns_support
        && !r.public_ip
        && !r.route_enabled
        && r.ingress.as_ref().is_none_or(Vec::is_empty)
}
pub(in crate::ec2) fn valid(r: &Network) -> bool {
    r.kind == KIND
        && id(&r.id, "igw-")
        && r.vpc_id.is_empty()
        && r.gateway_id.is_empty()
        && empty(r)
        && r.tags
            .as_ref()
            .is_none_or(|t| t.len() <= 50 && t.iter().all(|(k, v)| tags::pair(k, v)))
}
pub(in crate::ec2) fn link(r: &Network) -> bool {
    r.kind == LINK
        && r.stack_id == NATIVE
        && id(&r.gateway_id, "igw-")
        && id(&r.vpc_id, "vpc-")
        && r.id == format!("igwattach-{}", &r.gateway_id[4..])
        && empty(r)
        && r.tags.as_ref().is_none_or(BTreeMap::is_empty)
}

pub(super) fn referenced(
    tx: &Transaction<'_>,
    region: &str,
    gateway: &str,
    except: &str,
) -> Result<bool> {
    if tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_ec2_edge_associations WHERE region=? AND gateway=?)",
        [region, gateway],
        |r| r.get::<_, bool>(0),
    )? {
        return Ok(true);
    }
    let mut query = tx.prepare(
        "SELECT id FROM aws_ec2_network_resources WHERE region=? AND
        (kind IN (?,?) OR id GLOB 'igwattach-*' OR id GLOB 'rtbroute-*') ORDER BY id LIMIT 1001",
    )?;
    let ids = query
        .query_map([region, LINK, ROUTE], |r| r.get::<_, String>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    if ids.len() > 1000 {
        return Err(internal());
    }
    for child in ids {
        let row = store::load(tx, region, &child)?;
        if !id(&row.gateway_id, "igw-")
            || (child.starts_with("igwattach-") || row.kind == LINK && row.stack_id == NATIVE)
                && !link(&row)
            || child.starts_with("rtbroute-") && row.kind != ROUTE
        {
            return Err(internal());
        }
        if row.gateway_id == gateway && row.id != except {
            return Ok(true);
        }
    }
    Ok(false)
}
fn detached(tx: &Transaction<'_>, region: &str, id: &str) -> Result<()> {
    Declarations::new(tx, region)?.unclaimed(tx, region, id)?;
    if referenced(tx, region, id, "")? {
        return Err(internal());
    }
    Ok(())
}
pub(super) fn create(
    tx: &Transaction<'_>,
    region: &str,
    id: String,
    tags: BTreeMap<String, String>,
) -> Result<Gateway> {
    let row = Network::gateway(id, region.into(), tags);
    if !valid(&row) {
        return Err(internal());
    }
    if tx.query_row("SELECT count(*) FROM aws_ec2_network_resources", [], |r| {
        r.get::<_, i64>(0)
    })? >= 1000
    {
        return Err(Failure::invalid(
            "InternetGatewayLimitExceeded",
            "The local network resource bound was reached.",
        ));
    }
    store::native_rows(tx, region)?;
    store::write(tx, &row, true)?;
    detached(tx, region, &row.id)?;
    Ok(Gateway {
        id: row.id,
        vpc: None,
        tags: row.tags.unwrap_or_default(),
    })
}
pub(super) fn delete(tx: &Transaction<'_>, region: &str, id: &str) -> Result<()> {
    let row = store::read(tx, region, id)?
        .filter(|r| r.kind == KIND)
        .ok_or_else(missing)?;
    if row.stack_id != NATIVE {
        return Err(Failure::invalid(
            "UnsupportedOperation",
            "This internet gateway is CloudFormation-managed; remove it through its stack.",
        ));
    }
    if !valid(&row) {
        return Err(internal());
    }
    Declarations::new(tx, region)?.unclaimed(tx, region, id)?;
    if referenced(tx, region, id, "")? {
        return Err(Failure::invalid(
            "DependencyViolation",
            "The internet gateway is still referenced; it was not deleted.",
        ));
    }
    let n=tx.execute("DELETE FROM aws_ec2_network_resources WHERE region=? AND id=? AND stack_id=? AND kind=? AND revision=1",[region,id,NATIVE,KIND])?;
    if n != 1 || store::read(tx, region, id)?.is_some() {
        return Err(internal());
    }
    detached(tx, region, id)
}

pub(super) fn vpc_shape(row: &Network) -> bool {
    row.kind == store::VPC
        && row.stack_id == NATIVE
        && id(&row.id, "vpc-")
        && row.vpc_id.is_empty()
        && row.subnet_id.is_empty()
        && row.gateway_id.is_empty()
        && row.route_table_id.is_empty()
        && !row.public_ip
        && !row.route_enabled
}
pub(super) fn read(tx: &Transaction<'_>, region: &str) -> Result<Vec<Gateway>> {
    Ok(snapshot(tx, region, false)?.gateways)
}

pub(in crate::ec2) fn graph(
    tx: &Transaction<'_>,
    region: &str,
) -> Result<(Vec<Network>, Vec<Network>)> {
    let state = snapshot(tx, region, false)?;
    Ok((state.links, state.routes))
}

pub(in crate::ec2) fn native_routes(tx: &Transaction<'_>, region: &str) -> Result<Vec<Network>> {
    Ok(snapshot(tx, region, true)?.routes)
}
#[derive(Default)]
struct Inventory {
    gateways: Vec<Gateway>,
    links: Vec<Network>,
    routes: Vec<Network>,
}

fn snapshot(tx: &Transaction<'_>, region: &str, routes_only: bool) -> Result<Inventory> {
    let declared = Declarations::new(tx, region)?;
    let ns = format!("ec2-network:{region}");
    // A native route read reserves its own ID space, independently of
    // CloudFormation gateways. A gateway read additionally verifies links.
    if routes_only {
        let conflict: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_cfn_ownership WHERE namespace=?
                 AND physical_id GLOB 'rtbroute-*')
             OR EXISTS(SELECT 1 FROM aws_ec2_network_resources
                 WHERE region=? AND stack_id<>? AND id GLOB 'rtbroute-*')",
            [ns.as_str(), region, NATIVE],
            |r| r.get(0),
        )?;
        if conflict {
            return Err(internal());
        }
    } else {
        // The separate CFN graph is not yet projected by this reader.
        if declared
            .0
            .values()
            .flatten()
            .any(|(_, kind)| matches!(kind.as_str(), KIND | LINK | ROUTE))
        {
            return Err(internal());
        }
        let blocked:bool=tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_cfn_ownership WHERE namespace=?1 AND
                (kind IN (?2,?3,?4) OR physical_id GLOB 'igwattach-*' OR physical_id GLOB 'rtbroute-*'))
             OR EXISTS(SELECT 1 FROM aws_ec2_network_resources WHERE region=?5 AND stack_id<>?6 AND
                (kind IN (?2,?3,?4) OR id GLOB 'rtbroute-*' OR id GLOB 'igwattach-*'))",
            [ns.as_str(),KIND,LINK,ROUTE,region,NATIVE],|r|r.get(0))?;
        if blocked {
            return Err(internal());
        }
    }
    let exists: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_ec2_network_resources WHERE region=? AND stack_id=?
         AND (kind=? OR id GLOB 'rtbroute-*' OR
            (NOT ? AND (kind IN (?,?) OR id GLOB 'igwattach-*'))))",
        rusqlite::params![region, NATIVE, ROUTE, routes_only, KIND, LINK],
        |r| r.get(0),
    )?;
    if !exists {
        return Ok(Inventory::default());
    }
    let network = store::native_rows(tx, region)?;
    let mut gateways = BTreeMap::new();
    let mut vpcs = BTreeSet::new();
    let mut used = BTreeSet::new();
    for row in &network {
        if row.id.starts_with("igwattach-") && row.kind != LINK {
            return Err(internal());
        }
        if row.kind == KIND {
            if !valid(row) {
                return Err(internal());
            }
            declared.unclaimed(tx, region, &row.id)?;
            gateways.insert(
                row.id.clone(),
                Gateway {
                    id: row.id.clone(),
                    vpc: None,
                    tags: row.tags.clone().unwrap_or_default(),
                },
            );
        } else if vpc_shape(row) {
            vpcs.insert(row.id.as_str());
        }
    }
    for row in network.iter().filter(|r| r.kind == LINK) {
        let gw = gateways.get_mut(&row.gateway_id).ok_or_else(internal)?;
        if !link(row)
            || !vpcs.contains(row.vpc_id.as_str())
            || gw.vpc.is_some()
            || !used.insert(&row.vpc_id)
        {
            return Err(internal());
        }
        declared.unclaimed(tx, region, &row.id)?;
        declared.unclaimed(tx, region, &row.vpc_id)?;
        gw.vpc = Some(row.vpc_id.clone());
    }
    let mut state = Inventory::default();
    let mut counts = BTreeMap::new();
    for row in network {
        if row.kind == LINK {
            state.links.push(row);
        } else if row.kind == ROUTE || row.id.starts_with("rtbroute-") {
            super::attachment::routes::validate(tx, &declared, &row, &gateways)?;
            let count = counts.entry(row.route_table_id.clone()).or_insert(0usize);
            *count += 1;
            if *count > 16 {
                return Err(internal());
            }
            state.routes.push(row);
        }
    }
    state.gateways = gateways.into_values().collect();
    Ok(state)
}
