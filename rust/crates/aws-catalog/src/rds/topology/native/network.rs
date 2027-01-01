//! Read-only view of the native EC2 network document. The SQL identity,
//! revision and native-only markers must agree even for unrelated children
//! encountered while checking the owner's routes.
use super::{Error, Result, prefix};
use crate::raw::normalize;
use serde::{
    Deserialize, Deserializer,
    de::{IgnoredAny, MapAccess, Visitor},
};
use sha2::{Digest, Sha256};
use std::{
    collections::BTreeMap,
    fmt::{self, Write},
    net::IpAddr,
};
const BAD: Error = Error::Invalid("network state identity invariant failed");

#[derive(Default)]
pub(super) struct Resource {
    id: String,
    pub(super) kind: String,
    region: String,
    pub(super) owner: String,
    pub(super) vpc: String,
    pub(super) revision: i64,
    pub(super) zone: String,
    pub(super) cidr: String,
    pub(super) public_ip: bool,
    pub(super) route_enabled: bool,
    main: String,
    repair: Option<Repair>,
    dns: i64,
    acl: Option<Acl>,
}

// Go matches exported EC2 fields case-insensitively and ignores a null
// assignment to a scalar. Keep that behavior for persisted revisions.
struct Document;
impl<'de> Visitor<'de> for Document {
    type Value = Resource;
    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("an EC2 network document")
    }
    fn visit_map<M: MapAccess<'de>>(
        self,
        mut fields: M,
    ) -> std::result::Result<Resource, M::Error> {
        let mut r = Resource::default();
        while let Some(key) = fields.next_key::<String>()? {
            macro_rules! scalar {
                ($field:ident) => {
                    if let Some(v) = fields.next_value::<Option<_>>()? {
                        r.$field = v
                    }
                };
            }
            match key.to_ascii_lowercase().as_str() {
                "id" => scalar!(id),
                "kind" => scalar!(kind),
                "region" => scalar!(region),
                "stackid" => scalar!(owner),
                "vpcid" => scalar!(vpc),
                "revision" => scalar!(revision),
                "availabilityzone" => scalar!(zone),
                "cidr" => scalar!(cidr),
                "publicip" => scalar!(public_ip),
                "routeenabled" => scalar!(route_enabled),
                "mainroutetableid" => scalar!(main),
                "mainrouterepair" => r.repair = fields.next_value()?,
                "nativednsupdates" => scalar!(dns),
                "nativeaclrules" => r.acl = fields.next_value()?,
                "subnetid" | "gatewayid" | "routetableid" | "description" => {
                    fields.next_value::<Option<String>>()?;
                }
                "dnshostnames" | "dnssupport" => {
                    fields.next_value::<Option<bool>>()?;
                }
                "tags" => {
                    fields.next_value::<Option<BTreeMap<String, Option<String>>>>()?;
                }
                "ingress" => {
                    fields.next_value::<Option<Vec<Option<Ingress>>>>()?;
                }
                _ => {
                    fields.next_value::<IgnoredAny>()?;
                }
            }
        }
        Ok(r)
    }
}
impl<'de> Deserialize<'de> for Resource {
    fn deserialize<D: Deserializer<'de>>(d: D) -> std::result::Result<Self, D::Error> {
        d.deserialize_map(Document)
    }
}
#[derive(Deserialize)]
struct Ingress {
    #[serde(rename = "Protocol")]
    _protocol: Option<String>,
    #[serde(rename = "FromPort")]
    _from: Option<i64>,
    #[serde(rename = "ToPort")]
    _to: Option<i64>,
    #[serde(rename = "CIDR")]
    _cidr: Option<String>,
    #[serde(rename = "Group")]
    _group: Option<String>,
    #[serde(rename = "Description")]
    _description: Option<String>,
}
#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Repair {
    version: i64,
    plan_digest: String,
}
fn hex(s: &str, n: usize) -> bool {
    s.len() == n && s.bytes().all(|b| matches!(b,b'a'..=b'f'|b'0'..=b'9'))
}
fn valid(r: &Resource) -> bool {
    let native = r.owner == "ec2:native";
    let vpc = native && r.kind == "AWS::EC2::VPC";
    if !vpc && (!r.main.is_empty() || r.repair.is_some() || r.dns != 0) {
        return false;
    }
    if let Some(m) = &r.repair {
        let hash = Sha256::digest(format!(
            "tenkacloud/ec2/native-vpc/main/v1\0rtb-\0{}\0{}",
            r.region, r.id
        ));
        let mut table = String::from("rtb-");
        for byte in &hash[..9] {
            write!(table, "{byte:02x}").expect("String write");
        }
        table.truncate(4 + 17);
        if m.version != 1
            || !hex(&m.plan_digest, 64)
            || !r.id.strip_prefix("vpc-").is_some_and(|id| hex(id, 17))
            || r.main != table
        {
            return false;
        }
    }
    if r.dns != 0 || r.repair.is_some() {
        let base = if r.repair.is_some() { 2 } else { 1 };
        if r.dns < 0 || r.revision < base || r.revision - base != r.dns {
            return false;
        }
    }
    r.acl
        .as_ref()
        .is_none_or(|acl| native && r.kind == "AWS::EC2::NetworkAcl" && acl.valid(r.revision))
}

pub(super) fn decode(
    raw: &str,
    region: &str,
    id: &str,
    kind: &str,
    owner: &str,
    revision: i64,
) -> Result<Resource> {
    let r: Resource = serde_json::from_slice(&normalize(raw.as_bytes())).map_err(|_| BAD)?;
    if r.id != id
        || r.kind != kind
        || r.region != region
        || r.owner != owner
        || r.revision != revision
        || !valid(&r)
    {
        return Err(BAD);
    }
    Ok(r)
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Acl {
    updates: i64,
    entries: Option<Vec<Entry>>,
}
#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Entry {
    rule: i64,
    protocol: String,
    action: String,
    egress: bool,
    #[serde(rename = "CIDR")]
    cidr: String,
    #[serde(rename = "IPv6CIDR")]
    ipv6: String,
    #[serde(rename = "ICMP")]
    icmp: Option<Icmp>,
    port_range: Option<Ports>,
}
#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Icmp {
    #[serde(rename = "Type")]
    kind: i64,
    code: i64,
}
#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Ports {
    from: i64,
    to: i64,
}
impl Acl {
    fn valid(&self, rev: i64) -> bool {
        let entries = self.entries.as_deref().unwrap_or_default();
        if self.updates < 1
            || self.updates.checked_add(1) != Some(rev)
            || entries.len() > 40
            || entries.len() as i64 > self.updates
        {
            return false;
        }
        let mut last = None;
        let mut counts = [0; 2];
        for e in entries {
            let key = (e.egress, e.rule);
            let count = &mut counts[usize::from(e.egress)];
            *count += 1;
            if *count > 20 || last.is_some_and(|prior| prior >= key) || !e.valid() {
                return false;
            }
            last = Some(key);
        }
        true
    }
}
impl Entry {
    fn valid(&self) -> bool {
        if !(1..32767).contains(&self.rule) || !matches!(self.action.as_str(), "allow" | "deny") {
            return false;
        }
        let v6 = self.cidr.is_empty();
        if v6 == self.ipv6.is_empty() {
            return false;
        }
        let block = if v6 { &self.ipv6 } else { &self.cidr };
        let Some((addr, bits)) = prefix(block) else {
            return false;
        };
        let masked = match addr {
            IpAddr::V4(v) => v.to_bits().trailing_zeros() >= 32 - bits,
            IpAddr::V6(v) => v.to_bits().trailing_zeros() >= 128 - bits,
        };
        if !masked
            || *block != format!("{addr}/{bits}")
            || addr.is_ipv6() != v6
            || matches!(addr,IpAddr::V6(v) if v.to_ipv4_mapped().is_some())
        {
            return false;
        }
        let Ok(p) = self.protocol.parse::<i64>() else {
            return false;
        };
        if !(-1..=255).contains(&p)
            || self.protocol != p.to_string()
            || matches!(p, 6 | 17) != self.port_range.is_some()
            || (p == 1 || p == 58 && v6) != self.icmp.is_some()
        {
            return false;
        }
        self.port_range
            .as_ref()
            .is_none_or(|v| 0 <= v.from && v.from <= v.to && v.to <= 65535)
            && self.icmp.as_ref().is_none_or(|i| {
                (-1..=255).contains(&i.kind)
                    && (-1..=255).contains(&i.code)
                    && (i.kind != -1 || i.code == -1)
            })
    }
}
