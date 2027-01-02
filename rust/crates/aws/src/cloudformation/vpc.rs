//! A stack VPC has no EC2-native default children. Its physical identity,
//! ownership claim, events and network row belong to the stack transaction.
use super::{
    Error, Result, internal,
    records::{Record, Resource},
    store::{authorize, namespace},
};
use crate::ec2::store::{Network, load, write};
use rusqlite::{Transaction, params};
use serde_json::Value;
use std::{collections::BTreeMap, net::Ipv4Addr};
use tenka_sim_core::policy::Snapshot;

pub(crate) mod security;
mod topology;
const SUBNET: &str = "AWS::EC2::Subnet";
const IGW: &str = "AWS::EC2::InternetGateway";
const LINK: &str = "AWS::EC2::VPCGatewayAttachment";
const TABLE: &str = "AWS::EC2::RouteTable";
const ROUTE: &str = "AWS::EC2::Route";
const ASSOC: &str = "AWS::EC2::SubnetRouteTableAssociation";
pub(super) fn member(kind: &str) -> bool {
    matches!(
        kind,
        KIND | SUBNET | IGW | LINK | TABLE | ROUTE | ASSOC | security::KIND
    )
}
pub(super) fn compile_child(
    stack: &Record,
    key: &str,
    kind: &str,
    properties: &Value,
    attrs: &mut BTreeMap<String, String>,
) -> Result<String> {
    let row = crate::ec2::gateway::compile_network(
        stack,
        &Resource {
            kind: kind.into(),
            logical_id: key.into(),
            properties: properties.clone(),
            ..Default::default()
        },
    )?;
    let mut attr = |field: &str, v: &str| {
        attrs.insert(format!("{key}.{field}"), v.into());
    };
    match kind {
        SUBNET => {
            attr("SubnetId", &row.id);
            attr("VpcId", &row.vpc_id);
            attr("AvailabilityZone", &row.availability_zone);
        }
        IGW => attr("InternetGatewayId", &row.id),
        TABLE => attr("RouteTableId", &row.id),
        security::KIND => {
            attr("GroupId", &row.id);
            attr("VpcId", &row.vpc_id);
        }
        ASSOC => attr("Id", &row.id),
        _ => {}
    }
    Ok(row.id)
}
pub(super) const KIND: &str = "AWS::EC2::VPC";

pub(crate) fn prefix(raw: &Value) -> Result<String> {
    let s = raw
        .as_str()
        .ok_or_else(|| Error::validation("CIDR must be a string"))?;
    let bad = || Error::validation("unsupported IPv4 CIDR");
    let (ip, bits) = s.split_once('/').ok_or_else(bad)?;
    let ip = ip.parse::<Ipv4Addr>().map_err(|_| bad())?;
    let width = bits.parse::<u32>().map_err(|_| bad())?;
    if !(16..=28).contains(&width) || width.to_string() != bits {
        return Err(bad());
    }
    let masked = Ipv4Addr::from(u32::from(ip) & (u32::MAX << (32 - width)));
    Ok(format!("{masked}/{width}"))
}

pub(crate) fn flag(p: &Value, key: &str, default: bool) -> Result<bool> {
    match p.get(key) {
        None => Ok(default),
        Some(Value::Bool(b)) => Ok(*b),
        Some(Value::String(s)) if s == "true" => Ok(true),
        Some(Value::String(s)) if s == "false" => Ok(false),
        _ => Err(Error::validation(format!("{key} must be Boolean"))),
    }
}

pub(crate) fn tags(raw: &Value) -> Result<BTreeMap<String, String>> {
    let mut out = BTreeMap::new();
    if raw.is_null() {
        return Ok(out);
    }
    let list = raw
        .as_array()
        .filter(|v| v.len() <= 50)
        .ok_or_else(|| Error::validation("invalid network tags"))?;
    for item in list {
        let bad = || Error::validation("invalid network tag");
        let m = item.as_object().filter(|m| m.len() == 2).ok_or_else(bad)?;
        let key = m.get("Key").and_then(Value::as_str).ok_or_else(bad)?;
        let value = m.get("Value").and_then(Value::as_str).ok_or_else(bad)?;
        if key.is_empty()
            || key.len() > 128
            || value.len() > 256
            || key.to_lowercase().starts_with("aws:")
        {
            return Err(bad());
        }
        if out.insert(key.into(), value.into()).is_some() {
            return Err(Error::validation("duplicate tag"));
        }
    }
    Ok(out)
}

pub(crate) fn network(stack: &Record, key: &str, p: &Value) -> Result<Network> {
    if let Some(fields) = p.as_object() {
        for field in fields.keys() {
            if !matches!(
                field.as_str(),
                "CidrBlock" | "EnableDnsHostnames" | "EnableDnsSupport" | "Tags"
            ) {
                return Err(Error::validation(format!(
                    "unsupported {KIND} property {field}"
                )));
            }
        }
    }
    let hash = crate::sdk::digest_text(format!("{}\0{key}", stack.id).as_bytes());
    let id = format!("vpc-{}", &hash[..17]);
    let tags = tags(&p["Tags"])?;
    let cidr = prefix(&p["CidrBlock"])?;
    let hostnames = flag(p, "EnableDnsHostnames", false)?;
    let support = flag(p, "EnableDnsSupport", true)?;
    if hostnames && !support {
        return Err(Error::validation("DNS hostnames require DNS support"));
    }
    Ok(Network::stack_vpc(
        id,
        stack.region.clone(),
        stack.id.clone(),
        cidr,
        support,
        hostnames,
        tags,
    ))
}

pub(super) fn compile(
    stack: &Record,
    key: &str,
    props: &Value,
    attrs: &mut BTreeMap<String, String>,
) -> Result<String> {
    let v = network(stack, key, props)?;
    attrs.insert(format!("{key}.VpcId"), v.id.clone());
    attrs.insert(format!("{key}.CidrBlock"), v.cidr);
    Ok(v.id)
}

pub(super) fn permissions(
    policy: &Snapshot,
    stack: &Record,
    r: &Resource,
    deleting: bool,
) -> Result<()> {
    let arn = format!(
        "arn:aws:ec2:{}:000000000000:vpc/{}",
        stack.region, r.physical_id
    );
    if deleting {
        return authorize(policy, "ec2:DeleteVpc", &arn);
    }
    authorize(policy, "ec2:CreateVpc", &arn)?;
    authorize(policy, "ec2:ModifyVpcAttribute", &arn)?;
    if r.properties["Tags"]
        .as_array()
        .is_some_and(|tags| !tags.is_empty())
    {
        authorize(policy, "ec2:CreateTags", &arn)?;
    }
    Ok(())
}

pub(super) fn create(tx: &Transaction<'_>, stack: &Record, r: &Resource) -> Result<()> {
    let mut v = crate::ec2::gateway::compile_network(stack, r)?;
    if v.id != r.physical_id {
        return Err(internal());
    }
    let claimed = tx.execute(
        "INSERT INTO aws_cfn_ownership VALUES(?,?,?,?)",
        params![namespace(stack, r), r.kind, r.physical_id, stack.id],
    )?;
    if claimed != 1
        || tx.query_row(
            "SELECT count(*) FROM aws_ec2_network_resources",
            [],
            |row| row.get::<_, i64>(0),
        )? >= 1000
    {
        return Err(internal());
    }
    // Prior writes in this stack must still agree with their indexed identity.
    topology::connect(tx, &mut v, &stack_networks(tx, stack)?)?;
    write(tx, &v, true).map_err(|_| internal())
}

pub(crate) fn stack_networks(tx: &Transaction<'_>, stack: &Record) -> Result<Vec<Network>> {
    let mut stmt=tx.prepare("SELECT id FROM aws_ec2_network_resources WHERE region=? AND stack_id=? ORDER BY id LIMIT 1001")?;
    let ids = stmt
        .query_map([&stack.region, &stack.id], |row| row.get::<_, String>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    if ids.len() > 1000 {
        return Err(internal());
    }
    ids.into_iter()
        .map(|id| load(tx, &stack.region, &id).map_err(|_| internal()))
        .collect()
}

pub(super) fn remove(tx: &Transaction<'_>, stack: &Record, r: &Resource) -> Result<()> {
    let v = load(tx, &stack.region, &r.physical_id).map_err(|_| internal())?;
    if v.stack_id != stack.id || v.kind != r.kind {
        return Err(internal());
    }
    // Also protect dependents written by Go, including resource kinds not
    // provisioned by this CloudFormation implementation yet.
    for child in stack_networks(tx, stack)? {
        if child.id == v.id {
            continue;
        }
        if [
            &child.vpc_id,
            &child.subnet_id,
            &child.route_table_id,
            &child.gateway_id,
        ]
        .contains(&&v.id)
            || child
                .ingress
                .iter()
                .flatten()
                .any(|rule| rule["Group"] == v.id)
        {
            return Err(internal());
        }
    }
    if tx.execute(
        "DELETE FROM aws_ec2_network_resources WHERE region=? AND id=? AND stack_id=?",
        [&stack.region, &r.physical_id, &stack.id],
    )? != 1
    {
        return Err(internal());
    }
    removed(tx, stack, r)
}

pub(super) fn removed(tx: &Transaction<'_>, stack: &Record, r: &Resource) -> Result<()> {
    let exists: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_ec2_network_resources WHERE region=? AND id=?)",
        [&stack.region, &r.physical_id],
        |row| row.get(0),
    )?;
    if exists { Err(internal()) } else { Ok(()) }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    fn stack() -> Record {
        Record {
            id: "stack-a".into(),
            name: "network".into(),
            region: "us-east-1".into(),
            ..Default::default()
        }
    }

    #[test]
    fn attributes_and_validation() -> Result<()> {
        let stack = stack();
        let mut attrs = BTreeMap::new();
        let id = compile(
            &stack,
            "Network",
            &json!({"CidrBlock":"10.1.2.3/16"}),
            &mut attrs,
        )?;
        assert_eq!(id, "vpc-0e75d20602adda89c");
        assert_eq!(attrs["Network.VpcId"], id);
        assert_eq!(attrs["Network.CidrBlock"], "10.1.0.0/16");
        for bad in [
            json!({"CidrBlock":"10.1.2.3/29"}),
            json!({"CidrBlock":"10.1.2.3/16","EnableDnsSupport":"false","EnableDnsHostnames":true}),
            json!({"CidrBlock":"10.1.2.3/16","Tags":[{"Key":"a","Value":""},{"Key":"a","Value":"b"}]}),
            json!({"CidrBlock":"10.1.2.3/16","Tags":[{"Key":"AWS:name","Value":""}]}),
        ] {
            assert!(network(&stack, "Network", &bad).is_err());
        }
        Ok(())
    }

    #[test]
    fn ownership_and_rollback() -> Result<()> {
        let mut db = crate::schema::test_db().unwrap();
        let stack = stack();
        let props = json!({"CidrBlock":"10.0.1.0/24","EnableDnsHostnames":"true","Tags":[{"Key":"Name","Value":"local"}]});
        let r = Resource {
            kind: KIND.into(),
            logical_id: "Network".into(),
            physical_id: compile(&stack, "Network", &props, &mut BTreeMap::new())?,
            properties: props,
            ..Default::default()
        };
        let tx = db.transaction()?;
        super::super::records::insert(&tx, &stack)?;
        create(&tx, &stack, &r)?;
        let row = load(&tx, &stack.region, &r.physical_id).map_err(|_| internal())?;
        assert!(row.dns_support && row.dns_hostnames);
        assert!(row.main_route_table_id.is_empty());
        let foreign = Record {
            id: "stack-b".into(),
            ..stack.clone()
        };
        assert!(remove(&tx, &foreign, &r).is_err());
        tx.execute(
            "UPDATE aws_ec2_network_resources SET revision=revision+1 WHERE id=?",
            [&r.physical_id],
        )?;
        let mut other = r.clone();
        other.logical_id = "Other".into();
        other.physical_id = compile(&stack, "Other", &other.properties, &mut BTreeMap::new())?;
        assert!(create(&tx, &stack, &other).is_err());
        removed(&tx, &stack, &other)?;
        tx.rollback()?;
        let tx = db.transaction()?;
        removed(&tx, &stack, &r)?;
        assert_eq!(
            tx.query_row("SELECT count(*) FROM aws_cfn_ownership", [], |r| r
                .get::<_, i64>(0))?,
            0
        );
        super::super::records::insert(&tx, &stack)?;
        create(&tx, &stack, &r)?;
        remove(&tx, &stack, &r)?;
        removed(&tx, &stack, &r)
    }
}
