//! EC2 native subnets. The caller holds the transaction from authorization
//! through readback, including both the parent grant and allocated-ID check.
pub(super) mod acl;
mod catalog_state;
mod read;
#[cfg(test)]
mod tests;

use super::{
    Failure, Result,
    store::{self, NATIVE, Network, ownership::Declarations},
    xml::escape,
};
pub use read::LocalSubnet;
pub(super) use read::readback;
use read::zone;
pub(super) use read::{Subnet, describe, list, local};
use rusqlite::{OptionalExtension, Transaction, params};
use std::{collections::BTreeMap, net::Ipv4Addr};
use tenka_sim_core::{
    Host, id,
    policy::{Decision, Snapshot},
};

const KIND: &str = "AWS::EC2::Subnet";
const CREATE: &str = "CreateSubnet";
const MODIFY: &str = "ModifySubnetAttribute";

fn require(valid: bool) -> Result<()> {
    if valid {
        Ok(())
    } else {
        Err(Failure::internal())
    }
}

fn valid_id(s: &str, prefix: &str) -> bool {
    s.strip_prefix(prefix).is_some_and(|id| {
        (if prefix == "vpc-" {
            (8..=17).contains(&id.len())
        } else {
            matches!(id.len(), 8 | 17)
        }) && id
            .bytes()
            .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
    })
}

fn prefix(raw: &str) -> Option<(u32, u8)> {
    let (ip, bits) = raw.split_once('/')?;
    let ip = u32::from(ip.parse::<Ipv4Addr>().ok()?);
    let n = bits.parse::<u8>().ok()?;
    if n > 32 || n.to_string() != bits {
        return None;
    }
    Some((ip, n))
}

fn subnet_prefix(raw: &str) -> Option<String> {
    let (ip, bits) = prefix(raw)?;
    (16..=28)
        .contains(&bits)
        .then(|| format!("{}/{bits}", Ipv4Addr::from(ip & (u32::MAX << (32 - bits)))))
}
fn contains(parent: &str, child: &str) -> bool {
    let (Some((v, n)), Some((s, m))) = (prefix(parent), prefix(child)) else {
        return false;
    };
    n <= m && (n == 0 || (v ^ s) >> (32 - n) == 0)
}

#[derive(Debug, Default)]
pub(super) struct Mutation {
    action: String,
    id: String,
    vpc: String,
    cidr: String,
    ipv6: String,
    az: String,
    public: Option<bool>,
    pub dry_run: bool,
}
pub(super) fn parse(action: &str, fields: &BTreeMap<String, Vec<String>>) -> Result<Mutation> {
    let mut q = Mutation {
        action: action.into(),
        ..Mutation::default()
    };
    for (k, values) in fields {
        let [v] = values.as_slice() else {
            return Err(Failure::invalid(
                "InvalidParameterValue",
                &format!("Parameter {k} must be sent once."),
            ));
        };
        match (action, k.as_str()) {
            (_, "Action" | "Version") => {}
            (_, "DryRun") if v == "false" || (v == "true" && action != MODIFY) => {
                q.dry_run = v == "true"
            }
            (CREATE, "VpcId") => q.vpc.clone_from(v),
            (CREATE, "CidrBlock") => q.cidr.clone_from(v),
            (CREATE, "Ipv6CidrBlock") => q.ipv6.clone_from(v),
            (CREATE, "AvailabilityZone") if !v.is_empty() => q.az.clone_from(v),
            ("DeleteSubnet" | MODIFY, "SubnetId") => q.id.clone_from(v),
            (MODIFY, "MapPublicIpOnLaunch.Value") => {
                q.public = Some(v.parse().map_err(|_| {
                    Failure::invalid(
                        "InvalidParameterValue",
                        "MapPublicIpOnLaunch.Value must be true or false.",
                    )
                })?)
            }
            _ => {
                return Err(Failure::invalid(
                    "UnsupportedOperation",
                    &format!("Parameter {k} is not supported by local {action}."),
                ));
            }
        }
    }
    if action == CREATE {
        if q.vpc.is_empty() || q.cidr.is_empty() {
            return Err(Failure::invalid(
                "MissingParameter",
                "VpcId and CidrBlock are required.",
            ));
        }
        if !valid_id(&q.vpc, "vpc-") {
            return Err(Failure::invalid(
                "InvalidVpcID.Malformed",
                "VpcId is not a valid VPC ID.",
            ));
        }
        q.cidr = subnet_prefix(&q.cidr).ok_or_else(|| {
            Failure::invalid(
                "InvalidSubnet.Range",
                "CidrBlock must be an IPv4 range between /16 and /28.",
            )
        })?;
    } else {
        if q.id.is_empty() {
            return Err(Failure::invalid(
                "MissingParameter",
                "SubnetId is required.",
            ));
        }
        if !valid_id(&q.id, "subnet-") {
            return Err(Failure::invalid(
                "InvalidSubnetID.Malformed",
                "SubnetId is not a valid subnet ID.",
            ));
        }
        if action == MODIFY && q.public.is_none() {
            return Err(Failure::invalid(
                "MissingParameter",
                "MapPublicIpOnLaunch.Value is required.",
            ));
        }
    }
    Ok(q)
}

fn arn(region: &str, kind: &str, id: &str) -> String {
    format!("arn:aws:ec2:{region}:000000000000:{kind}/{id}")
}
impl Mutation {
    pub(super) fn authorize(&self, region: &str, policy: &Snapshot) -> Result<()> {
        let action = format!("ec2:{}", self.action);
        let check = |kind: &str, id: &str| {
            let target = arn(region, kind, id);
            if policy.decision(&action, &target) == Decision::Allowed {
                Ok(())
            } else {
                Err(Failure::denied(
                    "UnauthorizedOperation",
                    &format!("You are not authorized to perform {action} on {target}."),
                ))
            }
        };
        if self.action == CREATE {
            check("vpc", &self.vpc)?;
            check("subnet", "*")
        } else {
            check("subnet", &self.id)
        }
    }
    pub(super) fn apply(
        self,
        tx: &Transaction<'_>,
        host: &dyn Host,
        region: &str,
        policy: &Snapshot,
    ) -> Result<String> {
        if self.action == CREATE {
            let az = if self.az.is_empty() {
                format!("{region}a")
            } else {
                self.az
            };
            if !zone(region, &az) {
                return Err(Failure::invalid(
                    "InvalidParameterValue",
                    "AvailabilityZone must be a supported zone of this region.",
                ));
            }
            let id = format!(
                "subnet-{}",
                &id::random_hex::<9>(host).map_err(|_| Failure::internal())?[..17]
            );
            if policy.decision("ec2:CreateSubnet", &arn(region, "subnet", &id)) != Decision::Allowed
            {
                return Err(Failure::denied(
                    "UnauthorizedOperation",
                    "You are not authorized to create this subnet.",
                ));
            }
            let row = Network::subnet(id, region.into(), self.vpc, self.cidr, az);
            let mut subnet = add(tx, &row)?;
            if !self.ipv6.is_empty() {
                subnet
                    .ipv6
                    .push(catalog_state::associate(tx, host, &row, &self.ipv6)?);
            }
            return Ok(format!("<subnet>{}</subnet>", subnet.xml()));
        }
        let row = store::read(tx, region, &self.id)?
            .filter(|r| r.kind == KIND)
            .ok_or_else(|| {
                Failure::invalid(
                    "InvalidSubnetID.NotFound",
                    "The subnet does not exist in this region.",
                )
            })?;
        if row.stack_id != NATIVE {
            return Err(Failure::invalid(
                "UnsupportedOperation",
                if self.public.is_some() {
                    "CloudFormation owns this subnet; native settings do not change its stack."
                } else {
                    "CloudFormation owns this subnet; delete its stack to remove it."
                },
            ));
        }
        readback(tx, &row)?;
        if let Some(on) = self.public {
            modify(tx, row, on)?;
        } else {
            remove(tx, &row)?;
        }
        Ok("<return>true</return>".into())
    }
}

fn add(tx: &Transaction<'_>, r: &Network) -> Result<Subnet> {
    let read = read::validate_range(tx, r, true)?;
    let marked = acl::marked(tx, r)?;
    let before = tx.total_changes();
    if tx.query_row(
        "SELECT count(*) FROM aws_ec2_network_resources",
        [],
        |row| row.get::<_, i64>(0),
    )? >= 1000
    {
        return Err(Failure::invalid(
            "SubnetLimitExceeded",
            "The local limit of 1000 network resources has been reached.",
        ));
    }
    for v in store::native_rows(tx, &r.region)? {
        if v.kind == KIND
            && v.vpc_id == r.vpc_id
            && (contains(&v.cidr, &r.cidr) || contains(&r.cidr, &v.cidr))
        {
            return Err(Failure::invalid(
                "InvalidSubnet.Conflict",
                "The subnet CIDR overlaps an existing subnet of this VPC.",
            ));
        }
    }
    store::write(tx, r, true)?;
    acl::bind(tx, r, marked)?;
    require(tx.total_changes() == before + 1 + u64::from(marked))?;
    Ok(read)
}

fn modify(tx: &Transaction<'_>, mut r: Network, on: bool) -> Result<()> {
    let parent = store::load(tx, &r.region, &r.vpc_id)?;
    let check = |row: &Network| {
        let declarations = Declarations::new(tx, &row.region)?;
        declarations.unclaimed(tx, &row.region, &row.id)?;
        declarations.unclaimed(tx, &row.region, &row.vpc_id)
    };
    check(&r)?;
    if r.public_ip == on {
        return Ok(());
    }
    r.public_ip = on;
    r.revision = r.revision.checked_add(1).ok_or_else(Failure::internal)?;
    store::write(tx, &r, false)?;
    let saved = store::load(tx, &r.region, &r.id)?;
    require(
        readback(tx, &saved)?.public_ipv4 == Some(on)
            && parent == store::load(tx, &r.region, &r.vpc_id)?,
    )?;
    check(&saved)
}

fn remove(tx: &Transaction<'_>, r: &Network) -> Result<()> {
    catalog_state::release(tx, r)?;
    let marked = acl::marked(tx, r)?;
    let before = tx.total_changes();
    acl::unbind(tx, r, marked)?;
    require(
        tx.execute(
            "DELETE
             FROM aws_ec2_network_resources
             WHERE region=? AND id=?
             AND kind=? AND stack_id=? AND revision=?",
            params![r.region, r.id, KIND, NATIVE, r.revision],
        )? == 1,
    )?;
    require(
        store::read(tx, &r.region, &r.id)?.is_none()
            && tx.total_changes() == before + 1 + u64::from(marked),
    )?;
    acl::absent(tx, r)
}

pub(super) fn validate(tx: &Transaction<'_>, v: &Network) -> Result<()> {
    readback(tx, v).map(|_| ()).map_err(|_| Failure::internal())
}
