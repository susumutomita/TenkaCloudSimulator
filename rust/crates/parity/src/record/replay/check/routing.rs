//! Strict S2-12 and S2-13 fixture bindings. Learn a random ID only from its create
//! response, and derive the associated local identifiers on both sides.
use super::*;
use sha2::{Digest, Sha256};

pub(super) fn field<'a>(xml: &'a str, name: &str) -> Result<&'a str> {
    let (_, rest) = xml
        .split_once(&format!("<{name}>"))
        .context("missing XML field")?;
    let (value, _) = rest
        .split_once(&format!("</{name}>"))
        .context("missing XML end tag")?;
    ensure!(!value.contains('<'), "nested XML field");
    Ok(value)
}
fn derived(prefix: &str, key: String) -> String {
    let hex = format!("{:x}", Sha256::digest(key.as_bytes()));
    format!("{prefix}{}", &hex[..17])
}
fn children(id: &str) -> Vec<String> {
    if id.starts_with("vpc-") {
        vec![
            derived(
                "vpc-cidr-assoc-",
                format!("tenkacloud/ec2/vpc-cidr/v1\0us-east-1\0{id}"),
            ),
            derived(
                "rtb-",
                format!("tenkacloud/ec2/native-vpc/main/v1\0rtb-\0us-east-1\0{id}"),
            ),
            derived(
                "acl-",
                format!("tenkacloud/ec2/native-acl/v1\0acl-\0us-east-1\0{id}\0{}", 1),
            ),
        ]
    } else if id.starts_with("subnet-") {
        (1..=3)
            .map(|generation| {
                derived(
                    "aclassoc-",
                    format!(
                        "tenkacloud/ec2/native-acl/v1\0aclassoc-\0us-east-1\0{id}\0{}",
                        generation
                    ),
                )
            })
            .collect()
    } else if let Some(suffix) = id.strip_prefix("rtb-") {
        vec![format!("rtbroute-{suffix}")]
    } else if let Some(suffix) = id.strip_prefix("igw-") {
        vec![format!("igwattach-{suffix}")]
    } else {
        vec![]
    }
}
fn dns(id: &str) -> Result<String> {
    let n = u32::from_str_radix(id.get(..8).context("invalid ELB ID")?, 16)?;
    Ok(format!(
        "parity-web-{n:010}.us-east-1.elb.simulator.invalid"
    ))
}
fn valid(s: &str, prefix: &str, size: usize) -> bool {
    s.strip_prefix(prefix).is_some_and(|v| {
        v.len() == size
            && v.bytes()
                .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
    })
}
pub(super) fn millis(value: &str) -> bool {
    value.len() == 24 && value.as_bytes()[19] == b'.' && value.ends_with('Z') && date(value).is_ok()
}
// Go orders the SubnetZones object by the generated subnet names. Change
// only their order after binding IDs; keep the rest of the JSON byte-exact.
fn sort_zones(raw: &str) -> Result<String> {
    let Some((_, suffix)) = raw.split_once("\"SubnetZones\":") else {
        return Ok(raw.into());
    };
    let (data, _) = suffix.split_once('}').context("invalid zone map")?;
    let data = format!("{data}}}");
    let zones: BTreeMap<String, String> = serde_json::from_str(&data)?;
    ensure!(zones.len() == 2, "expected two subnets");
    Ok(raw.replacen(&data, &serde_json::to_string(&zones)?, 1))
}

impl Check<'_> {
    fn created(&mut self, path: &str, id: &str, x: &str, y: &str) -> Result<()> {
        if !millis(x) || !millis(y) {
            self.diff(path);
            return Ok(());
        }
        let pair = (x.to_owned(), y.to_owned());
        if self
            .elb_created
            .entry(id.into())
            .or_insert_with(|| pair.clone())
            != &pair
        {
            self.diff(path);
        }
        self.time(path, date(x)?, date(y)?);
        Ok(())
    }
    pub(super) fn routing_xml(
        &mut self,
        path: &str,
        op: &str,
        status: u16,
        x: &str,
        y: &str,
    ) -> Result<()> {
        let mut expected = x.to_owned();
        if status == 200 {
            if op.starts_with("ec2:") {
                expected = self.ec2_xml(path, op, x, y)?;
            }
            if op == "elasticloadbalancing:RegisterTargets" {
                self.registration = Some(
                    *self
                        .clock
                        .dates
                        .last()
                        .context("missing registration date")?,
                );
            }
            if op == "elasticloadbalancing:DeregisterTargets" {
                self.registration = None;
            }
            let binding = match op {
                "ec2:CreateVolume" => Some(("volumeId", "vol-", 17)),
                "ec2:CreateSnapshot" | "ec2:CopySnapshot" => Some(("snapshotId", "snap-", 17)),
                "ec2:CreateRouteTable" => Some(("routeTableId", "rtb-", 17)),
                "ec2:CreateInternetGateway" => Some(("internetGatewayId", "igw-", 17)),
                "ec2:CreateNetworkAcl" => Some(("networkAclId", "acl-", 17)),
                "ec2:AssociateRouteTable" => Some(("associationId", "rtbassoc-", 17)),
                "ec2:ReplaceRouteTableAssociation" => Some(("newAssociationId", "rtbassoc-", 17)),
                "ec2:CreateVpc" => Some(("vpcId", "vpc-", 17)),
                "ec2:CreateSecurityGroup" => Some(("groupId", "sg-", 17)),
                "ec2:CreateSubnet" => Some(("subnetId", "subnet-", 17)),
                "elasticloadbalancing:CreateLoadBalancer" => Some(("LoadBalancerArn", "", 16)),
                "elasticloadbalancing:CreateTargetGroup" => Some(("TargetGroupArn", "", 16)),
                "elasticloadbalancing:CreateListener" => Some(("ListenerArn", "", 16)),
                _ => None,
            };
            if let Some((tag, prefix, size)) = binding {
                let a = field(x, tag)?.rsplit('/').next().unwrap_or_default();
                let b = field(y, tag)?.rsplit('/').next().unwrap_or_default();
                ensure!(
                    valid(a, prefix, size) && valid(b, prefix, size),
                    "invalid {tag}"
                );
                self.id(path, a, b, !self.ids.forward.contains_key(a));
                for (left, right) in children(a).iter().zip(children(b)) {
                    self.id(path, left, &right, true);
                }
                if tag == "LoadBalancerArn" {
                    self.id(path, &dns(a)?, &dns(b)?, true);
                }
            }
            if matches!(
                op,
                "elasticloadbalancing:CreateLoadBalancer"
                    | "elasticloadbalancing:DescribeLoadBalancers"
            ) && x.contains("<LoadBalancerArn>")
            {
                let id = field(x, "LoadBalancerArn")?
                    .rsplit('/')
                    .next()
                    .context("missing ID")?;
                let (a, b) = (field(x, "CreatedTime")?, field(y, "CreatedTime")?);
                self.created(&format!("{path}/Created"), id, a, b)?;
                expected = expected.replacen(a, b, 1);
            }
        }
        if self.replace(&expected) != y {
            self.diff(path);
        } else if x != y {
            self.note("bound-routing", path);
        }
        Ok(())
    }

    // The only target is unattached. Its initial due second is set by
    // RegisterTargets, and cannot have advanced via a health probe.
    pub(in super::super) fn registration_due(&mut self, path: &str, x: i64, y: i64) -> Result<()> {
        let (a, b) = self
            .registration
            .context("missing successful registration")?;
        let observed = |sec: i64, stamp: f64| (0.0..=1.0).contains(&(stamp - sec as f64));
        if !observed(x, a) || !observed(y, b) {
            self.diff(path);
        } else {
            self.time(path, x as f64, y as f64);
        }
        Ok(())
    }

    pub(in super::super) fn routing_document(
        &mut self,
        path: &str,
        x: &str,
        y: &str,
    ) -> Result<()> {
        let a: Value = serde_json::from_str(x)?;
        let b: Value = serde_json::from_str(y)?;
        let id = a["ID"].as_str().context("missing ELB document ID")?;
        let old = a["Created"].as_str().context("missing ELB timestamp")?;
        let new = b["Created"].as_str().context("missing ELB timestamp")?;
        self.created(&format!("{path}/Created"), id, old, new)?;
        let mapped = self.replace(&x.replacen(old, new, 1));
        if sort_zones(&mapped)? != y {
            self.diff(path);
        } else if x != y {
            self.note("bound-routing", path);
        }
        Ok(())
    }
}

#[test]
fn derived_values_and_zone_keys() -> Result<()> {
    assert_eq!(
        children("vpc-aa58316f88721dd2b"),
        [
            "vpc-cidr-assoc-2b99d5088ee929035",
            "rtb-92f33f4eb07fac807",
            "acl-e4689fd9e4bc975e0"
        ]
    );
    assert_eq!(
        children("subnet-0d46c378d0706452e"),
        [
            "aclassoc-76687fd7668855a96",
            "aclassoc-bbad812844c72dd6a",
            "aclassoc-97574377da9d4e634"
        ]
    );
    assert_eq!(
        dns("42577f4929ab725e")?,
        "parity-web-1113030473.us-east-1.elb.simulator.invalid"
    );
    assert_eq!(
        sort_zones(r#"{"SubnetZones":{"b":"a","a":"b"},"x":1}"#)?,
        r#"{"SubnetZones":{"a":"b","b":"a"},"x":1}"#
    );
    assert!(!valid("vpc-abcd", "vpc-", 17));
    assert!(!millis("2026-12-29T18:12:27.87Z"));
    Ok(())
}
