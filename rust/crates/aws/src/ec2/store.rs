//! VPC lifecycle. The caller commits only after all ownership witnesses and
//! the system children have been read back in this same transaction.
use super::{Failure, Result};
use crate::parameters::wire::encode;
use rusqlite::{OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::collections::BTreeMap;
use tenka_sim_core::{Host, id};
pub(super) mod catalog;
pub(super) mod ownership;
#[cfg(not(target_family = "wasm"))]
pub mod repair;
pub(super) use ownership::{Declarations, main_id, verify_main};
use ownership::{default_acl, main_table};
#[cfg(test)]
mod tests;
pub(super) const NATIVE: &str = "ec2:native";
pub(super) const VPC: &str = "AWS::EC2::VPC";
pub(super) const TABLE: &str = "AWS::EC2::RouteTable";
const PROFILE: &str = "ipv4-default-v1";

#[derive(Debug, Serialize, Deserialize, PartialEq)]
#[serde(rename_all = "PascalCase")]
struct Repair {
    version: i64,
    plan_digest: String,
}
fn zero(n: &i64) -> bool {
    *n == 0
}

// Keep declaration order and the distinction between nil and empty maps.
// In particular the system table has null Tags and a new VPC has {}.
#[derive(Debug, Default, Serialize, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields, rename_all = "PascalCase")]
pub(crate) struct Network {
    #[serde(rename = "ID")]
    pub id: String,
    pub kind: String,
    pub region: String,
    #[serde(rename = "StackID")]
    pub stack_id: String,
    #[serde(rename = "MainRouteTableID", skip_serializing_if = "String::is_empty")]
    pub main_route_table_id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    main_route_repair: Option<Repair>,
    #[serde(rename = "NativeDNSUpdates", skip_serializing_if = "zero")]
    pub native_dns_updates: i64,
    #[serde(rename = "NativeACLRules", skip_serializing_if = "Option::is_none")]
    pub(super) native_acl_rules: Option<super::acl::Rules>,
    #[serde(rename = "VPCID", alias = "vpcid", alias = "VpcId")]
    pub vpc_id: String,
    #[serde(rename = "SubnetID")]
    pub subnet_id: String,
    #[serde(rename = "GatewayID", alias = "gatewayId")]
    pub gateway_id: String,
    #[serde(
        rename = "RouteTableID",
        alias = "routetableid",
        alias = "RouteTableId"
    )]
    pub route_table_id: String,
    #[serde(rename = "CIDR")]
    pub cidr: String,
    pub availability_zone: String,
    pub description: String,
    #[serde(rename = "DNSHostnames")]
    pub dns_hostnames: bool,
    #[serde(rename = "DNSSupport")]
    pub dns_support: bool,
    #[serde(rename = "PublicIP")]
    pub public_ip: bool,
    pub route_enabled: bool,
    #[serde(
        deserialize_with = "crate::cfn::vpc::security::deserialize_ingress",
        serialize_with = "crate::cfn::vpc::security::serialize_ingress"
    )]
    pub ingress: Option<Vec<Value>>,
    pub(crate) tags: Option<BTreeMap<String, String>>,
    pub revision: i64,
}
#[derive(Debug)]
pub(super) struct Resource {
    row: Network,
    pub tags: BTreeMap<String, String>,
    pub dhcp_options: String,
    pub ipv4: Vec<(String, String)>,
    pub ipv6: Vec<(String, String)>,
}
impl std::ops::Deref for Resource {
    type Target = Network;
    fn deref(&self) -> &Network {
        &self.row
    }
}

fn require(ok: bool) -> Result<()> {
    if ok { Ok(()) } else { Err(Failure::internal()) }
}
pub(crate) fn read(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Option<Network>> {
    let row: Option<(String, String, String, i64)> = tx
        .query_row(
            "SELECT document,kind,stack_id,revision
        FROM aws_ec2_network_resources
        WHERE region=? AND id=?",
            [region, id],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?)),
        )
        .optional()?;
    let Some((raw, kind, owner, revision)) = row else {
        return Ok(None);
    };
    let v: Network = serde_json::from_str(&raw).map_err(|_| Failure::internal())?;
    require(
        v.id == id
            && v.region == region
            && v.kind == kind
            && v.stack_id == owner
            && v.revision == revision
            && revision > 0,
    )?;
    v.validate()?;
    Ok(Some(v))
}
pub(crate) fn load(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Network> {
    read(tx, region, id)?.ok_or_else(Failure::internal)
}
pub(crate) fn write(tx: &Transaction<'_>, v: &Network, create: bool) -> Result<()> {
    let doc = encode(v);
    let changed = if create {
        tx.execute(
            "INSERT INTO aws_ec2_network_resources(region,id,stack_id,kind,document,revision)
        VALUES(?,?,?,?,?,?)",
            params![v.region, v.id, v.stack_id, v.kind, doc, v.revision],
        )?
    } else {
        tx.execute(
            "UPDATE aws_ec2_network_resources
        SET document=?,revision=?
        WHERE region=? AND id=? AND stack_id=? AND revision=?",
            params![doc, v.revision, v.region, v.id, v.stack_id, v.revision - 1],
        )?
    };
    require(changed == 1 && &load(tx, &v.region, &v.id)? == v)
}
pub(super) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    cidr: &str,
    tags: BTreeMap<String, String>,
    ipv6: bool,
) -> Result<Resource> {
    let id = format!(
        "vpc-{}",
        &id::random_hex::<9>(host).map_err(|_| Failure::internal())?[..17]
    );
    if tx.query_row("SELECT count(*) FROM aws_ec2_network_resources", [], |r| {
        r.get::<_, i64>(0)
    })? > 998
    {
        return Err(Failure::invalid(
            "VpcLimitExceeded",
            "The local limit of 1000 network resources has been reached.",
        ));
    }
    native_rows(tx, region)?;
    let v = Network {
        id: id.clone(),
        region: region.into(),
        kind: VPC.into(),
        stack_id: NATIVE.into(),
        cidr: cidr.into(),
        tags: Some(tags),
        dns_support: true,
        main_route_table_id: main_table(region, &id),
        revision: 1,
        ..Default::default()
    };
    let before = tx.total_changes();
    write(tx, &v, true)?;
    let declared = Declarations::new(tx, region)?;
    let main = &v.main_route_table_id;
    let retired: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1
        FROM aws_ec2_native_route_table_replay
        WHERE region=? AND route_table_id=?)",
        [region, main],
        |r| r.get(0),
    )?;
    require(!retired)?;
    write(
        tx,
        &Network {
            id: main.clone(),
            kind: TABLE.into(),
            region: region.into(),
            stack_id: NATIVE.into(),
            vpc_id: id.clone(),
            cidr: cidr.into(),
            revision: 1,
            ..Default::default()
        },
        true,
    )?;
    verify_main(tx, &v, &declared)?;
    let acl = default_acl(region, &id);
    require(
        tx.execute(
            "INSERT INTO aws_ec2_native_acl_defaults(region,vpc_id,acl_id,profile) VALUES(?,?,?,?)",
            [region, &id, &acl, PROFILE],
        )? == 1,
    )?;
    require(
        tx.total_changes() == before + 3
            && load(tx, region, &id)? == v
            && ownership::acl(tx, &v, &declared)?.is_some(),
    )?;
    let mut out = Resource::new(v);
    if ipv6 {
        out.assign_ipv6(tx, host)?;
    }
    Ok(out)
}
// createEC2Network and DescribeVpcs both validate identities of all
// existing native rows in this region before trusting the snapshot.
pub(super) fn native_rows(tx: &Transaction<'_>, region: &str) -> Result<Vec<Network>> {
    let mut stmt = tx.prepare(
        "SELECT id FROM aws_ec2_network_resources
        WHERE region=? AND stack_id=? ORDER BY id LIMIT 1001",
    )?;
    let mut out = Vec::new();
    for id in stmt.query_map([region, NATIVE], |r| r.get::<_, String>(0))? {
        require(out.len() < 1000)?;
        out.push(load(tx, region, &id?)?);
    }
    Ok(out)
}

// Route inventory checks native main slots even when a table is missing.
// Unrelated stack-owned VPCs do not belong to this projection.
pub(super) fn route_parents(tx: &Transaction<'_>, region: &str) -> Result<Vec<Resource>> {
    let declared = Declarations::new(tx, region)?;
    let mut out = Vec::new();
    let mut stmt=tx.prepare("SELECT id FROM aws_ec2_network_resources WHERE region=? AND stack_id=? AND kind IN (?,?) ORDER BY id")?;
    for id in stmt.query_map([region, NATIVE, VPC, TABLE], |r| r.get::<_, String>(0))? {
        let v = load(tx, region, &id?)?;
        if v.kind == VPC {
            verify_main(tx, &v, &declared)?;
            out.push(Resource::new(v));
        } else {
            ownership::table(tx, &v, &declared)?;
        }
    }
    catalog::decorate(tx, region, &mut out)?;
    Ok(out)
}
pub(super) fn describe(tx: &Transaction<'_>, region: &str) -> Result<Vec<Resource>> {
    let declared = Declarations::new(tx, region)?;
    let mut out = declared.owned(tx, region)?;
    let rows = native_rows(tx, region)?;
    if rows.iter().any(|v| {
        matches!(
            v.kind.as_str(),
            super::gateway::KIND | super::gateway::LINK | "AWS::EC2::Route"
        ) || v.id.starts_with("igwattach-")
            || v.id.starts_with("rtbroute-")
    }) {
        super::gateway::validate_native(tx, region)?;
    }
    let mut associated = std::collections::BTreeSet::new();
    for v in rows {
        match v.kind.as_str() {
            "AWS::EC2::SubnetRouteTableAssociation" => {
                super::routes::association::validate(tx, &v)?;
                require(associated.insert(v.subnet_id))?;
            }
            super::gateway::KIND if super::gateway::valid(&v) => {}
            super::gateway::LINK if super::gateway::valid_link(&v) => {}
            "AWS::EC2::Route" => {}
            VPC => {
                verify_main(tx, &v, &declared)?;
                out.push(Resource::new(v));
            }
            "AWS::EC2::Subnet" => super::subnet::validate(tx, &v)?,
            "AWS::EC2::SecurityGroup" => {
                super::security::read(tx, region, &v.id)?;
            }
            "AWS::EC2::NetworkAcl" => {
                super::acl::read(tx, region, &v.id)?;
            }
            TABLE => ownership::table(tx, &v, &declared)?,
            _ => return Err(Failure::internal()),
        }
    }
    require(out.len() <= 1000)?;
    catalog::decorate(tx, region, &mut out)?;
    out.sort_by(|a, b| a.id.cmp(&b.id));
    Ok(out)
}
pub(super) fn attribute(
    tx: &Transaction<'_>,
    region: &str,
    id: &str,
    name: &str,
    value: Option<bool>,
) -> Result<bool> {
    let mut v = read(tx, region, id)?
        .filter(|v| v.kind == VPC)
        .ok_or_else(|| {
            Failure::invalid(
                "InvalidVpcID.NotFound",
                "The VPC does not exist in this region.",
            )
        })?;
    let declared = Declarations::new(tx, region)?;
    if v.stack_id == NATIVE {
        verify_main(tx, &v, &declared)?;
    } else {
        declared.require_owner(tx, &v)?;
        if value.is_some() {
            return Err(Failure::invalid(
                "UnsupportedOperation",
                "CloudFormation owns this VPC. Native DNS settings do not change its stack.",
            ));
        }
    }
    let hostnames = match name {
        "enableDnsHostnames" => true,
        "enableDnsSupport" => false,
        _ => return Err(Failure::internal()),
    };
    let old = if hostnames {
        v.dns_hostnames
    } else {
        v.dns_support
    };
    let Some(new) = value else { return Ok(old) };
    if hostnames && new && !v.dns_support {
        return Err(Failure::invalid(
            "InvalidParameterCombination",
            "Enable DNS support before enabling DNS hostnames.",
        ));
    }
    if old != new {
        let raw: String = tx.query_row(
            "SELECT document FROM aws_ec2_network_resources WHERE region=? AND id=?",
            [region, id],
            |r| r.get(0),
        )?;
        require(raw == encode(&v) && v.revision < i64::MAX)?;
        if hostnames {
            v.dns_hostnames = new;
        } else {
            v.dns_support = new;
        }
        v.native_dns_updates += 1;
        v.revision += 1;
        write(tx, &v, false)?;
        verify_main(tx, &v, &Declarations::new(tx, region)?)?;
    }
    Ok(true)
}
pub(super) fn delete(tx: &Transaction<'_>, region: &str, id: &str) -> Result<()> {
    let v = read(tx, region, id)?
        .filter(|v| v.kind == VPC)
        .ok_or_else(|| {
            Failure::invalid(
                "InvalidVpcID.NotFound",
                &format!("The vpc ID '{id}' does not exist"),
            )
        })?;
    if v.stack_id != NATIVE {
        return Err(Failure::invalid(
            "UnsupportedOperation",
            &format!("The vpc '{id}' is managed by CloudFormation. Delete its stack instead."),
        ));
    }
    let declared = Declarations::new(tx, region)?;
    verify_main(tx, &v, &declared)?;
    if ownership::dependents(tx, &v, true)? {
        return Err(Failure::invalid(
            "DependencyViolation",
            &format!("The vpc '{id}' has dependencies and cannot be deleted."),
        ));
    }
    catalog::release(tx, &v)?;
    let acl = ownership::acl(tx, &v, &declared)?;
    let before = tx.total_changes();
    let mut want = 1;
    if let Some(acl) = acl {
        require(
            tx.execute(
                "DELETE
        FROM aws_ec2_native_acl_defaults
        WHERE region=? AND vpc_id=? AND acl_id=? AND profile=?",
                [region, id, &acl, PROFILE],
            )? == 1,
        )?;
        want += 1;
    }
    if !v.main_route_table_id.is_empty() {
        require(
            tx.execute(
                "DELETE
        FROM aws_ec2_network_resources
        WHERE region=? AND id=? AND stack_id=? AND kind=? AND revision=1",
                [region, &v.main_route_table_id, NATIVE, TABLE],
            )? == 1,
        )?;
        want += 1;
    }
    require(
        tx.execute(
            "DELETE
        FROM aws_ec2_network_resources
        WHERE region=? AND id=? AND stack_id=? AND revision=?",
            params![region, id, NATIVE, v.revision],
        )? == 1,
    )?;
    require(
        tx.total_changes() == before + want
            && read(tx, region, id)?.is_none()
            && ownership::acl(tx, &v, &declared)?.is_none(),
    )?;
    ownership::retired(tx, &v)
}

impl Network {
    pub(super) fn security(
        id: String,
        region: String,
        vpc_id: String,
        description: String,
        tags: BTreeMap<String, String>,
    ) -> Self {
        Self {
            id,
            region,
            vpc_id,
            description,
            tags: Some(tags),
            revision: 1,
            kind: "AWS::EC2::SecurityGroup".into(),
            stack_id: NATIVE.into(),
            ..Default::default()
        }
    }
    pub(super) fn acl(
        id: String,
        region: String,
        vpc_id: String,
        tags: BTreeMap<String, String>,
    ) -> Self {
        Self {
            id,
            region,
            vpc_id,
            tags: Some(tags),
            revision: 1,
            kind: "AWS::EC2::NetworkAcl".into(),
            stack_id: NATIVE.into(),
            ..Default::default()
        }
    }
    pub(super) fn route_table(
        id: String,
        region: String,
        vpc_id: String,
        cidr: String,
        tags: BTreeMap<String, String>,
    ) -> Self {
        Self {
            id,
            region,
            vpc_id,
            cidr,
            tags: Some(tags),
            revision: 1,
            kind: TABLE.into(),
            stack_id: NATIVE.into(),
            ..Default::default()
        }
    }
    pub(super) fn association(
        id: String,
        region: String,
        vpc_id: String,
        subnet_id: String,
        route_table_id: String,
    ) -> Self {
        Self {
            id,
            region,
            vpc_id,
            subnet_id,
            route_table_id,
            revision: 1,
            kind: "AWS::EC2::SubnetRouteTableAssociation".into(),
            stack_id: NATIVE.into(),
            ..Default::default()
        }
    }
    pub(super) fn route(
        id: String,
        region: String,
        vpc_id: String,
        route_table_id: String,
        gateway_id: String,
        cidr: String,
    ) -> Self {
        Self {
            id,
            region,
            vpc_id,
            route_table_id,
            gateway_id,
            cidr,
            route_enabled: true,
            revision: 1,
            kind: "AWS::EC2::Route".into(),
            stack_id: NATIVE.into(),
            ..Default::default()
        }
    }
    pub(super) fn gateway(id: String, region: String, tags: BTreeMap<String, String>) -> Self {
        Self {
            id,
            region,
            tags: Some(tags),
            revision: 1,
            kind: super::gateway::KIND.into(),
            stack_id: NATIVE.into(),
            ..Default::default()
        }
    }
    pub(super) fn gateway_link(
        id: String,
        region: String,
        gateway_id: String,
        vpc_id: String,
    ) -> Self {
        Self {
            id,
            region,
            gateway_id,
            vpc_id,
            revision: 1,
            kind: super::gateway::LINK.into(),
            stack_id: NATIVE.into(),
            ..Default::default()
        }
    }
    pub(super) fn subnet(
        id: String,
        region: String,
        vpc_id: String,
        cidr: String,
        availability_zone: String,
    ) -> Self {
        Self {
            id,
            region,
            vpc_id,
            cidr,
            availability_zone,
            revision: 1,
            kind: "AWS::EC2::Subnet".into(),
            stack_id: NATIVE.into(),
            ..Default::default()
        }
    }
    pub(crate) fn stack_vpc(
        id: String,
        region: String,
        stack_id: String,
        cidr: String,
        dns_support: bool,
        dns_hostnames: bool,
        tags: BTreeMap<String, String>,
    ) -> Self {
        Self {
            id,
            region,
            stack_id,
            cidr,
            dns_support,
            dns_hostnames,
            tags: Some(tags),
            kind: VPC.into(),
            revision: 1,
            ..Default::default()
        }
    }
}
