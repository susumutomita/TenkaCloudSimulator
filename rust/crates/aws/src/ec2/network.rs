//! EC2 stack topology and frame admission. Read the stack under the actor's
//! gate. The callback owns neither SQL locks nor the right to change policy.
mod actor;
mod database;
#[cfg(test)]
mod tests;
pub use super::store::Network;
pub use actor::{Actor, Guard, Lease, Registry};
use serde::{Deserialize, Serialize, Serializer};
use sha2::{Digest, Sha256};
use std::{
    collections::BTreeMap,
    net::{IpAddr, Ipv4Addr},
};

pub type Result<T> = std::result::Result<T, Box<dyn std::error::Error + Send + Sync>>;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Scope {
    pub region: String,
    pub owner: String,
    pub subnet: String,
    pub groups: Vec<String>,
}
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
#[serde(default, rename_all = "PascalCase")]
pub struct Ingress {
    pub protocol: String,
    pub from_port: i64,
    pub to_port: i64,
    #[serde(rename = "CIDR")]
    pub cidr: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub group: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
}

fn nullable<S: Serializer, T: Serialize>(
    items: &[T],
    s: S,
) -> std::result::Result<S::Ok, S::Error> {
    (!items.is_empty()).then_some(items).serialize(s)
}

#[derive(Debug, Clone, Default, Serialize, PartialEq, Eq)]
#[serde(rename_all = "PascalCase")]
pub struct Snapshot {
    pub region: String,
    #[serde(rename = "StackID")]
    pub stack_id: String,
    #[serde(rename = "SubnetID")]
    pub subnet_id: String,
    #[serde(rename = "VPCCIDR")]
    pub vpc_cidr: String,
    #[serde(rename = "SubnetCIDR")]
    pub subnet_cidr: String,
    #[serde(rename = "GatewayIPv4")]
    pub gateway_ipv4: String,
    pub seal: String,
    pub public_route: bool,
    #[serde(rename = "SecurityGroupIDs", serialize_with = "nullable")]
    pub security_group_ids: Vec<String>,
    #[serde(serialize_with = "nullable")]
    pub ingress: Vec<Ingress>,
    #[serde(skip)]
    pub vpc_id: String,
}

pub struct PrivateSource {
    pub address: IpAddr,
    pub groups: Vec<String>,
}

struct Prefix(Ipv4Addr, u32);
impl Prefix {
    fn parse(raw: &str) -> Option<Self> {
        let (address, width) = raw.split_once('/')?;
        let bits = width.parse::<u32>().ok()?;
        if bits > 32 || bits.to_string() != width {
            return None;
        }
        Some(Self(address.parse().ok()?, bits))
    }
    fn contains(&self, ip: Ipv4Addr) -> bool {
        (self.0.to_bits() ^ ip.to_bits()).leading_zeros() >= self.1
    }
}

impl Snapshot {
    fn admits(&self, address: IpAddr, groups: &[String], port: i64) -> bool {
        let IpAddr::V4(ip) = address else {
            return false;
        };
        (1..=65535).contains(&port)
            && self.ingress.iter().any(|r| {
                r.protocol == "tcp"
                    && (r.from_port..=r.to_port).contains(&port)
                    && (Prefix::parse(&r.cidr).is_some_and(|p| p.contains(ip))
                        || !r.group.is_empty() && groups.contains(&r.group))
            })
    }
    pub fn allows_ingress(&self, address: IpAddr, port: i64) -> bool {
        self.public_route && self.admits(address, &[], port)
    }
    pub fn allows_private_ingress(&self, source: &PrivateSource, port: i64) -> bool {
        let IpAddr::V4(ip) = source.address else {
            return false;
        };
        Prefix::parse(&self.vpc_cidr).is_some_and(|p| p.contains(ip))
            && self.admits(source.address, &source.groups, port)
    }
    pub fn allows(&self, client: IpAddr, port: u16, source: Option<&PrivateSource>) -> bool {
        match source {
            Some(s) => self.allows_private_ingress(s, port.into()),
            None => self.allows_ingress(client, port.into()),
        }
    }
    fn scope(&self) -> Scope {
        Scope {
            region: self.region.clone(),
            owner: self.stack_id.clone(),
            subnet: self.subnet_id.clone(),
            groups: self.security_group_ids.clone(),
        }
    }
}

fn public(rows: &[Network], sub: &Network) -> bool {
    sub.public_ip
        && rows.iter().any(|a| {
            a.kind == "AWS::EC2::SubnetRouteTableAssociation"
                && a.subnet_id == sub.id
                && rows.iter().any(|route| {
                    route.kind == "AWS::EC2::Route"
                        && route.route_table_id == a.route_table_id
                        && route.cidr == "0.0.0.0/0"
                        && route.route_enabled
                        && rows.iter().any(|g| {
                            g.kind == "AWS::EC2::VPCGatewayAttachment"
                                && g.gateway_id == route.gateway_id
                                && g.vpc_id == sub.vpc_id
                        })
                })
        })
}

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Witness<'a> {
    resources: &'a [Network],
    snapshot: &'a Snapshot,
}

/// The store supplies validated rows for exactly one region and stack,
/// ordered by resource ID. The seal covers every row, not only the subnet.
pub fn snapshot(scope: &Scope, rows: &[Network]) -> Result<Snapshot> {
    const INVALID: &str = "invalid stored IPv4 subnet/VPC";
    if scope.owner.is_empty() || !(1..=5).contains(&scope.groups.len()) {
        return Err("network scope and security groups required".into());
    }
    if rows.len() > 1000 {
        return Err("network quota invariant".into());
    }
    if rows.windows(2).any(|w| w[0].id >= w[1].id)
        || rows
            .iter()
            .any(|r| r.stack_id != scope.owner || r.region != scope.region || r.revision < 1)
    {
        return Err("network state identity invariant failed".into());
    }
    let index: BTreeMap<_, _> = rows.iter().map(|r| (&r.id, r)).collect();
    let sub = index
        .get(&scope.subnet)
        .filter(|r| r.kind == "AWS::EC2::Subnet")
        .ok_or("unknown owned subnet")?;
    let vpc = index
        .get(&sub.vpc_id)
        .filter(|r| r.kind == "AWS::EC2::VPC")
        .ok_or("unknown VPC")?;
    let prefix = Prefix::parse(&sub.cidr).ok_or(INVALID)?;
    let parent = Prefix::parse(&vpc.cidr).ok_or(INVALID)?;
    if !(16..=28).contains(&prefix.1) || parent.1 > prefix.1 || !parent.contains(prefix.0) {
        return Err(INVALID.into());
    }
    let mut groups = scope.groups.clone();
    groups.sort();
    let mut ingress = Vec::new();
    for (i, id) in groups.iter().enumerate() {
        let sg = index
            .get(id)
            .filter(|g| {
                g.kind == "AWS::EC2::SecurityGroup"
                    && g.vpc_id == sub.vpc_id
                    && (i == 0 || groups[i - 1] != *id)
            })
            .ok_or("invalid owned security group")?;
        for rule in sg.ingress.iter().flatten() {
            ingress.push(Ingress::deserialize(rule)?);
        }
    }
    let mut out = Snapshot {
        region: scope.region.clone(),
        stack_id: scope.owner.clone(),
        subnet_id: sub.id.clone(),
        vpc_id: vpc.id.clone(),
        vpc_cidr: vpc.cidr.clone(),
        subnet_cidr: sub.cidr.clone(),
        gateway_ipv4: prefix
            .0
            .to_bits()
            .checked_add(1)
            .map(Ipv4Addr::from)
            .map_or_else(|| "invalid IP".into(), |ip| ip.to_string()),
        seal: String::new(),
        security_group_ids: groups,
        public_route: public(rows, sub),
        ingress,
    };
    let raw = crate::parameters::wire::encode(&Witness {
        resources: rows,
        snapshot: &out,
    });
    use std::fmt::Write;
    for b in Sha256::digest(raw) {
        write!(out.seal, "{b:02x}").expect("format hex");
    }
    Ok(out)
}
