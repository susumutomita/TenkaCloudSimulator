//! Recompile the network identity and metadata from the resolved declaration,
//! as in compileNetworkResource in ec2_network_cloudformation.go.
use super::{ASSOCIATION, KIND, LINK, Network, ROUTE, SUBNET, TABLE, VPC};
use crate::cfn::{
    Error, Result,
    records::{Record, Resource},
    vpc,
};
use std::net::Ipv4Addr;

fn default_route(raw: &serde_json::Value) -> Result<String> {
    let raw = raw
        .as_str()
        .ok_or_else(|| Error::validation("CIDR must be a string"))?;
    let bad = || Error::validation("unsupported IPv4 CIDR");
    let (ip, bits) = raw.split_once('/').ok_or_else(bad)?;
    ip.parse::<Ipv4Addr>().map_err(|_| bad())?;
    let n = bits.parse::<u8>().map_err(|_| bad())?;
    if n > 32 || n.to_string() != bits {
        return Err(bad());
    }
    if n != 0 {
        return Err(Error::validation(
            "only explicit default internet route is supported",
        ));
    }
    Ok("0.0.0.0/0".into())
}

pub(crate) fn compile_network(stack: &Record, member: &Resource) -> Result<Network> {
    let kind = member.kind.as_str();
    let p = &member.properties;
    let (prefix, allowed): (&str, &[&str]) = match kind {
        vpc::security::KIND => return vpc::security::compile(stack, member),
        VPC => return vpc::network(stack, &member.logical_id, p),
        SUBNET => (
            "subnet",
            &[
                "VpcId",
                "CidrBlock",
                "AvailabilityZone",
                "MapPublicIpOnLaunch",
                "Tags",
            ],
        ),
        KIND => ("igw", &["Tags"]),
        LINK => ("vpc-gateway-attachment", &["VpcId", "InternetGatewayId"]),
        TABLE => ("rtb", &["VpcId", "Tags"]),
        ROUTE => (
            "route",
            &["RouteTableId", "DestinationCidrBlock", "GatewayId"],
        ),
        ASSOCIATION => ("rtbassoc", &["RouteTableId", "SubnetId"]),
        _ => return Err(Error::validation("unsupported network resource")),
    };
    if let Some(fields) = p.as_object() {
        for name in fields.keys() {
            if !allowed.contains(&name.as_str()) {
                return Err(Error::validation(format!(
                    "unsupported {kind} property {name}"
                )));
            }
        }
    }
    let need = |key: &str| {
        p[key]
            .as_str()
            .filter(|s| (1..=128).contains(&s.len()))
            .map(String::from)
            .ok_or_else(|| Error::validation(format!("{key} requires a bounded ID")))
    };
    let digest = crate::sdk::digest_text(format!("{}\0{}", stack.id, member.logical_id).as_bytes());
    let mut out = Network::default();
    out.kind.clone_from(&member.kind);
    out.id = format!("{prefix}-{}", &digest[..17]);
    out.stack_id.clone_from(&stack.id);
    out.region.clone_from(&stack.region);
    out.revision = 1;
    out.tags = Some(vpc::tags(&p["Tags"])?);
    match kind {
        SUBNET => {
            out.vpc_id = need("VpcId")?;
            out.cidr = vpc::prefix(&p["CidrBlock"])?;
            out.public_ip = vpc::flag(p, "MapPublicIpOnLaunch", false)?;
            out.availability_zone = if let Some(az) = p.get("AvailabilityZone") {
                az.as_str()
                    .filter(|az| {
                        matches!(
                            az.strip_prefix(stack.region.as_str()),
                            Some("a" | "b" | "c")
                        )
                    })
                    .ok_or_else(|| Error::validation("unsupported local availability zone"))?
                    .into()
            } else {
                format!("{}a", stack.region)
            };
        }
        LINK => {
            out.vpc_id = need("VpcId")?;
            out.gateway_id = need("InternetGatewayId")?;
        }
        TABLE => out.vpc_id = need("VpcId")?,
        ROUTE => {
            out.route_table_id = need("RouteTableId")?;
            out.gateway_id = need("GatewayId")?;
            out.cidr = default_route(&p["DestinationCidrBlock"])?;
            out.route_enabled = true;
        }
        ASSOCIATION => {
            out.subnet_id = need("SubnetId")?;
            out.route_table_id = need("RouteTableId")?;
        }
        _ => {}
    }
    Ok(out)
}
