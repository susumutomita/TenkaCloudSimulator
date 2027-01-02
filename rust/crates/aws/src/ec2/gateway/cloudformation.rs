//! Gateway inventory must agree across stack declarations, typed claims,
//! and durable network rows. See projectCFNInternetGateways and
//! projectEC2RouteTables in internal/aws.
mod compile;
mod permissions;
use super::{
    BTreeMap, BTreeSet, Declarations, Gateway, KIND, LINK, NATIVE, Network, Result, Transaction,
    internal,
    inventory::{ROUTE, valid},
    store::{VPC, ownership::field},
    tags,
};
use crate::cfn::{
    records::{Record, Resource},
    vpc::stack_networks,
};
pub(crate) use compile::compile_network;
pub(crate) use permissions::stack_permissions;
use serde_json::Value;

const TABLE: &str = "AWS::EC2::RouteTable";
const SUBNET: &str = "AWS::EC2::Subnet";
const ASSOCIATION: &str = "AWS::EC2::SubnetRouteTableAssociation";
fn member(kind: &str) -> bool {
    matches!(
        kind,
        VPC | KIND | LINK | SUBNET | TABLE | ROUTE | ASSOCIATION
    )
}

fn stack(tx: &Transaction<'_>, region: &str, owner: &str) -> Result<Record> {
    let raw: String = tx.query_row(
        "SELECT document FROM aws_cfn_stacks WHERE id=? AND region=?",
        [owner, region],
        |r| r.get(0),
    )?;
    let doc: Value = serde_json::from_str(&raw).map_err(|_| internal())?;
    if field(&doc, "ID")? != owner || field(&doc, "Region")? != region {
        return Err(internal());
    }
    let mut stack = Record {
        id: owner.into(),
        region: region.into(),
        ..Record::default()
    };
    let entries = field(&doc, "Resources")?;
    if entries.is_null() {
        return Ok(stack);
    }
    for r in entries
        .as_array()
        .filter(|v| v.len() <= 100)
        .ok_or_else(internal)?
    {
        let kind = field(r, "Type")?.as_str().ok_or_else(internal)?;
        if !member(kind) {
            continue;
        }
        let properties = field(r, "Properties")?;
        if !properties.is_object() && !properties.is_null() {
            return Err(internal());
        }
        stack.resources.push(Resource {
            kind: kind.into(),
            logical_id: field(r, "LogicalID")?.as_str().ok_or_else(internal)?.into(),
            physical_id: field(r, "PhysicalID")?
                .as_str()
                .ok_or_else(internal)?
                .into(),
            properties: properties.clone(),
            ..Resource::default()
        });
    }
    Ok(stack)
}

fn claims(tx: &Transaction<'_>, ns: &str, owner: &str) -> Result<BTreeMap<String, String>> {
    let mut stmt = tx.prepare(
        "SELECT physical_id,kind FROM aws_cfn_ownership
        WHERE namespace=? AND stack_id=? LIMIT 1001",
    )?;
    let mut rows = stmt.query([ns, owner])?;
    let mut result = BTreeMap::new();
    let mut n = 0;
    while let Some(row) = rows.next()? {
        n += 1;
        let id: String = row.get(0)?;
        let kind: String = row.get(1)?;
        if n > 1000 || member(&kind) && result.insert(id, kind).is_some() {
            return Err(internal());
        }
    }
    Ok(result)
}

fn verify(
    stack: &Record,
    items: &[Network],
    mut claims: BTreeMap<String, String>,
    gateway_read: bool,
) -> Result<BTreeMap<String, String>> {
    let mut rows = BTreeMap::new();
    for row in items {
        if gateway_read && row.id.starts_with("igwattach-") {
            return Err(internal());
        }
        if !member(&row.kind) {
            continue;
        }
        if claims.remove(&row.id).as_ref() != Some(&row.kind)
            || rows.insert(row.id.as_str(), row).is_some()
        {
            return Err(internal());
        }
    }
    if !claims.is_empty() {
        return Err(internal());
    }
    let get = |id: &str, kind: &str| {
        rows.get(id)
            .copied()
            .filter(|r| r.kind == kind)
            .ok_or_else(internal)
    };
    let mut seen = BTreeSet::new();
    let mut links = BTreeMap::new();
    let mut attached = BTreeSet::new();
    for entry in &stack.resources {
        let saved = get(&entry.physical_id, &entry.kind)?;
        let mut expected = super::compile_network(stack, entry).map_err(|_| internal())?;
        if !seen.insert(&saved.id)
            || saved.id != expected.id
            || saved.route_table_id != expected.route_table_id
            || saved.subnet_id != expected.subnet_id
            || saved.gateway_id != expected.gateway_id
            || saved.cidr != expected.cidr
        {
            return Err(internal());
        }
        if matches!(saved.kind.as_str(), ROUTE | ASSOCIATION) {
            expected
                .vpc_id
                .clone_from(&get(&saved.route_table_id, TABLE)?.vpc_id);
        }
        if saved.vpc_id != expected.vpc_id {
            return Err(internal());
        }
        if !saved.vpc_id.is_empty() {
            get(&saved.vpc_id, VPC)?;
        }
        if (saved.kind == TABLE || gateway_read && saved.kind == KIND)
            && (saved
                .tags
                .iter()
                .flatten()
                .ne(expected.tags.iter().flatten())
                || saved.tags.iter().flatten().any(|(k, v)| !tags::pair(k, v))
                || saved.kind == KIND && !valid(saved))
        {
            return Err(internal());
        }
        if saved.kind == LINK {
            get(&saved.gateway_id, KIND)?;
            if links
                .insert(saved.gateway_id.clone(), saved.vpc_id.clone())
                .is_some()
                || !attached.insert(&saved.vpc_id)
            {
                return Err(internal());
            }
        }
    }
    if seen.len() != rows.len() {
        return Err(internal());
    }
    let mut routes = BTreeSet::new();
    let mut associated = BTreeSet::new();
    for row in items {
        if row.kind == ROUTE
            && (links.get(&row.gateway_id) != Some(&row.vpc_id)
                || !routes.insert(&row.route_table_id)
                || row.cidr != "0.0.0.0/0")
        {
            return Err(internal());
        }
        if row.kind == ASSOCIATION
            && (get(&row.subnet_id, SUBNET)?.vpc_id != row.vpc_id
                || !associated.insert(&row.subnet_id))
        {
            return Err(internal());
        }
    }
    Ok(links)
}

// Seed owners independently. A surviving declaration still enters validation
// after both the row and the claim have disappeared.
pub(super) fn owners(
    tx: &Transaction<'_>,
    region: &str,
    ns: &str,
    declared: &Declarations,
) -> Result<BTreeSet<String>> {
    let mut result: BTreeSet<String> = declared
        .0
        .values()
        .flatten()
        .filter(|(_, kind)| matches!(kind.as_str(), KIND | LINK | ROUTE))
        .map(|(owner, _)| owner.clone())
        .collect();
    let conflict: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_cfn_ownership
             WHERE namespace=? AND physical_id GLOB 'igwattach-*')",
        [ns],
        |r| r.get(0),
    )?;
    if conflict {
        return Err(internal());
    }
    let mut stmt = tx.prepare(
        "SELECT stack_id FROM aws_cfn_ownership WHERE namespace=?1 AND kind IN (?2,?3,?4)
         UNION SELECT stack_id FROM aws_ec2_network_resources WHERE region=?5
         AND (kind IN (?2,?3,?4) OR id GLOB 'rtbroute-*' OR id GLOB 'igwattach-*')
         ORDER BY 1 LIMIT 1001",
    )?;
    for owner in stmt.query_map([ns, KIND, LINK, ROUTE, region], |r| r.get::<_, String>(0))? {
        result.insert(owner?);
    }
    if result.len() > 1000 {
        return Err(internal());
    }
    Ok(result)
}

// Share the same snapshot checks, but only gateway reads compare the
// gateway's own tag values. A route references the gateway by identity.
fn projection(
    tx: &Transaction<'_>,
    region: &str,
    owner: &str,
    gateway_read: bool,
) -> Result<(Vec<Network>, BTreeMap<String, String>)> {
    let record = stack(tx, region, owner)?;
    let items = stack_networks(tx, &record).map_err(|_| internal())?;
    let ns = format!("ec2-network:{region}");
    let links = verify(&record, &items, claims(tx, &ns, owner)?, gateway_read)?;
    Ok((items, links))
}

pub(in crate::ec2) fn route_rows(
    tx: &Transaction<'_>,
    region: &str,
    owner: &str,
) -> Result<Vec<Network>> {
    Ok(projection(tx, region, owner, false)?.0)
}

pub(super) fn append(
    tx: &Transaction<'_>,
    region: &str,
    owners: BTreeSet<String>,
    native_count: usize,
    out: &mut Vec<Gateway>,
) -> Result<()> {
    let mut count = native_count;
    for owner in owners {
        if owner == NATIVE {
            continue;
        }
        let (items, mut links) = projection(tx, region, &owner, true)?;
        count += items.len();
        if count > 1000 {
            return Err(internal());
        }
        for row in items.into_iter().filter(|r| r.kind == KIND) {
            out.push(Gateway {
                managed_by: "cloudformation",
                vpc: links.remove(&row.id),
                id: row.id,
                tags: row.tags.unwrap_or_default(),
            });
        }
    }
    let mut used = BTreeSet::new();
    if out
        .iter()
        .filter_map(|gw| gw.vpc.as_ref())
        .any(|id| !used.insert(id))
    {
        return Err(internal());
    }
    out.sort_by(|a, b| a.id.cmp(&b.id));
    Ok(())
}

#[test]
fn native_reads_remain_disjoint_but_gateway_inventory_requires_all_witnesses() {
    use super::{inventory, store};
    use rusqlite::params;
    use serde_json::json;
    const REGION: &str = "us-east-1";
    const GW: &str = "igw-e65568d171226f8cd";
    const PARENT: &str = "vpc-51653afe2a1eaec2f";
    const ATTACH: &str = "vpc-gateway-attachment-ac7c07a5b83b26e3f";
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    inventory::create(&tx, REGION, "igw-01234567".into(), BTreeMap::new()).unwrap();
    let doc = json!({"ID":"owner","Region":REGION,"resources":[
        {"Type":VPC,"LogicalID":"Vpc","PhysicalID":PARENT,"Properties":{"CidrBlock":"10.0.0.0/16"}},
        {"Type":KIND,"LogicalID":"Internet","PhysicalID":GW,"Properties":{"Tags":[{"Key":"Name","Value":"public"}]}},
        {"Type":LINK,"LogicalID":"Link","PhysicalID":ATTACH,"Properties":{"VpcId":PARENT,"InternetGatewayId":GW}}
    ]});
    tx.execute(
        "INSERT INTO aws_cfn_stacks VALUES(?,'sample','owner',?)",
        params![REGION, doc.to_string()],
    )
    .unwrap();
    let record = stack(&tx, REGION, "owner").unwrap();
    for r in &record.resources {
        let row = compile_network(&record, r).unwrap();
        assert_eq!(row.id, r.physical_id);
        tx.execute(
            "INSERT INTO aws_cfn_ownership VALUES('ec2-network:us-east-1',?,?,'owner')",
            [&r.kind, &row.id],
        )
        .unwrap();
        store::write(&tx, &row, true).unwrap();
    }
    let rows = inventory::read(&tx, REGION).unwrap();
    assert_eq!(rows.len(), 2);
    assert_eq!(rows[0].managed_by, "ec2");
    assert_eq!(rows[1].managed_by, "cloudformation");
    assert_eq!(rows[1].vpc.as_deref(), Some(PARENT));
    assert_eq!(rows[1].tags["Name"], "public");
    tx.execute("UPDATE aws_ec2_network_resources SET document=json_set(document,'$.Tags.Name','drift') WHERE id=?",[GW]).unwrap();
    assert!(inventory::read(&tx, REGION).is_err());
    tx.execute(
        "DELETE FROM aws_ec2_network_resources WHERE stack_id='owner'",
        [],
    )
    .unwrap();
    tx.execute("DELETE FROM aws_cfn_ownership WHERE stack_id='owner'", [])
        .unwrap();
    assert!(inventory::read(&tx, REGION).is_err());
    inventory::validate_native(&tx, REGION).unwrap();
    assert!(inventory::native_routes(&tx, REGION).unwrap().is_empty());
}
