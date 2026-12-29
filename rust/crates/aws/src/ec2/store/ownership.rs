//! A CloudFormation declaration and the claims index are independent
//! witnesses. Neither a missing index entry nor a missing tag grants ownership.
use super::*;
use sha2::{Digest, Sha256};
use std::fmt::Write;
use std::net::Ipv4Addr;

pub(in crate::ec2) fn derived(prefix: &str, key: String) -> String {
    let digest = Sha256::digest(key.as_bytes());
    let mut out = prefix.to_owned();
    for b in &digest[..9] {
        write!(out, "{b:02x}").expect("write into String");
    }
    out.truncate(prefix.len() + 17);
    out
}
pub(in crate::ec2) fn main_id(prefix: &str, region: &str, id: &str) -> String {
    derived(
        prefix,
        format!("tenkacloud/ec2/native-vpc/main/v1\0{prefix}\0{region}\0{id}"),
    )
}
pub(super) fn main_table(region: &str, id: &str) -> String {
    main_id("rtb-", region, id)
}
pub(in crate::ec2) fn default_acl(region: &str, id: &str) -> String {
    derived(
        "acl-",
        format!("tenkacloud/ec2/native-acl/v1\0acl-\0{region}\0{id}\0{}", 1),
    )
}
fn hex(s: &str) -> bool {
    s.bytes()
        .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
}
fn cidr(s: &str) -> bool {
    let Some((addr, bits)) = s.split_once('/') else {
        return false;
    };
    let (Ok(a), Ok(n)) = (addr.parse::<Ipv4Addr>(), bits.parse::<u32>()) else {
        return false;
    };
    (16..=28).contains(&n) && bits.len() == 2 && a.to_bits().trailing_zeros() >= 32 - n
}
impl Network {
    pub(super) fn validate(&self) -> Result<()> {
        if self.kind != VPC || self.stack_id != NATIVE {
            return require(
                self.main_route_table_id.is_empty()
                    && self.main_route_repair.is_none()
                    && self.native_dns_updates == 0
                    && (self.native_acl_rules.is_none()
                        || (self.kind == "AWS::EC2::NetworkAcl"
                            && super::super::acl::valid_rules(self))),
            );
        }
        let id = self.id.strip_prefix("vpc-").ok_or_else(Failure::internal)?;
        require(
            (8..=17).contains(&id.len())
                && hex(id)
                && cidr(&self.cidr)
                && self.native_acl_rules.is_none(),
        )?;
        let base = if let Some(repair) = &self.main_route_repair {
            require(
                repair.version == 1
                    && repair.plan_digest.len() == 64
                    && hex(&repair.plan_digest)
                    && id.len() == 17
                    && !self.main_route_table_id.is_empty(),
            )?;
            2
        } else {
            1
        };
        require(
            self.native_dns_updates >= 0
                && self.revision - base == self.native_dns_updates
                && (self.main_route_table_id.is_empty()
                    || self.main_route_table_id == main_table(&self.region, &self.id)),
        )
    }
}

#[derive(Default)]
pub(in crate::ec2) struct Declarations(pub(in crate::ec2) BTreeMap<String, Vec<(String, String)>>);
pub(in crate::ec2) fn field<'a>(doc: &'a Value, name: &str) -> Result<&'a Value> {
    let mut fields = doc
        .as_object()
        .ok_or_else(Failure::internal)?
        .iter()
        .filter(|(key, _)| key.eq_ignore_ascii_case(name));
    let value = fields.next().map_or(&Value::Null, |(_, v)| v);
    require(fields.next().is_none())?;
    Ok(value)
}
impl Declarations {
    pub(in crate::ec2) fn new(tx: &Transaction<'_>, region: &str) -> Result<Self> {
        let mut result = Self::default();
        let mut stmt = tx.prepare(
            "SELECT id,document FROM aws_cfn_stacks WHERE region=? ORDER BY id LIMIT 101",
        )?;
        let mut rows = stmt.query([region])?;
        let mut count = 0;
        while let Some(row) = rows.next()? {
            count += 1;
            let owner: String = row.get(0)?;
            let doc: Value =
                serde_json::from_str(&row.get::<_, String>(1)?).map_err(|_| Failure::internal())?;
            require(
                count <= 100 && field(&doc, "ID")? == &owner && field(&doc, "Region")? == region,
            )?;
            let resources = field(&doc, "Resources")?;
            if resources.is_null() {
                continue;
            }
            let items = resources.as_array().ok_or_else(Failure::internal)?;
            require(items.len() <= 100)?;
            for r in items {
                let kind = field(r, "Type")?.as_str().ok_or_else(Failure::internal)?;
                if !matches!(
                    kind,
                    VPC | TABLE
                        | "AWS::EC2::Subnet"
                        | "AWS::EC2::InternetGateway"
                        | "AWS::EC2::VPCGatewayAttachment"
                        | "AWS::EC2::Route"
                        | "AWS::EC2::SubnetRouteTableAssociation"
                        | "AWS::EC2::SecurityGroup"
                        | "AWS::EC2::NetworkAcl"
                        | "AWS::EC2::SubnetNetworkAclAssociation"
                ) {
                    continue;
                }
                let id = field(r, "PhysicalID")?
                    .as_str()
                    .ok_or_else(Failure::internal)?;
                require(!id.starts_with("igwattach-") && !id.starts_with("rtbroute-"))?;
                result
                    .0
                    .entry(id.into())
                    .or_default()
                    .push((owner.clone(), kind.into()));
            }
        }
        Ok(result)
    }
    pub(in crate::ec2) fn unclaimed(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        id: &str,
    ) -> Result<()> {
        let claimed:bool=tx.query_row("SELECT EXISTS(SELECT 1
        FROM aws_cfn_ownership
        WHERE physical_id=?
        AND (namespace=? OR (namespace=? AND kind IN ('AWS::EC2::NetworkAcl','AWS::EC2::SubnetNetworkAclAssociation'))))",
 params![id,format!("ec2-network:{region}"),region],|r|r.get(0))?;
        require(!claimed && !self.0.contains_key(id))
    }
    pub(super) fn require_owner(&self, tx: &Transaction<'_>, v: &Network) -> Result<()> {
        let Some([(owner, kind)]) = self.0.get(&v.id).map(Vec::as_slice) else {
            return Err(Failure::internal());
        };
        require(owner == &v.stack_id && kind == VPC && v.stack_id != NATIVE)?;
        let (all, ours): (i64, i64) = tx.query_row(
            "SELECT count(*),count(CASE WHEN kind=? AND stack_id=? THEN 1 END)
        FROM aws_cfn_ownership
        WHERE namespace=? AND physical_id=?",
            params![VPC, v.stack_id, format!("ec2-network:{}", v.region), v.id],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        require(all == 1 && ours == 1)
    }
    pub(super) fn owned(&self, tx: &Transaction<'_>, region: &str) -> Result<Vec<Resource>> {
        let mut stmt = tx.prepare(
            "SELECT o.physical_id
        FROM aws_cfn_ownership o
        JOIN aws_cfn_stacks s ON s.id=o.stack_id
        WHERE o.namespace=? AND o.kind=? AND s.region=? ORDER BY o.physical_id LIMIT 1001",
        )?;
        let mut out = Vec::new();
        for id in stmt.query_map(params![format!("ec2-network:{region}"), VPC, region], |r| {
            r.get::<_, String>(0)
        })? {
            let v = load(tx, region, &id?)?;
            require(out.len() < 1000 && v.kind == VPC)?;
            self.require_owner(tx, &v)?;
            out.push(Resource::new(v));
        }
        Ok(out)
    }
}

fn table_fields(r: &Network) -> Result<()> {
    require(
        r.kind == TABLE
            && r.stack_id == NATIVE
            && r.subnet_id.is_empty()
            && r.gateway_id.is_empty()
            && r.route_table_id.is_empty()
            && r.availability_zone.is_empty()
            && r.description.is_empty()
            && !r.dns_hostnames
            && !r.dns_support
            && !r.public_ip
            && !r.route_enabled
            && r.ingress.as_ref().is_none_or(Vec::is_empty),
    )
}
pub(in crate::ec2) fn verify_main(
    tx: &Transaction<'_>,
    v: &Network,
    declared: &Declarations,
) -> Result<()> {
    declared.unclaimed(tx, &v.region, &v.id)?;
    if v.main_route_table_id.is_empty() {
        return Ok(());
    }
    let t = load(tx, &v.region, &v.main_route_table_id)?;
    table_fields(&t)?;
    require(
        t.revision == 1
            && t.tags.as_ref().is_none_or(BTreeMap::is_empty)
            && t.vpc_id == v.id
            && t.cidr == v.cidr,
    )?;
    let association = main_id("rtbassoc-", &v.region, &v.id);
    declared.unclaimed(tx, &v.region, &association)?;
    declared.unclaimed(tx, &v.region, &t.id)?;
    require(read(tx, &v.region, &association)?.is_none())
}
pub(in crate::ec2) fn table(
    tx: &Transaction<'_>,
    t: &Network,
    declared: &Declarations,
) -> Result<()> {
    table_fields(t)?;
    let v = load(tx, &t.region, &t.vpc_id)?;
    require(
        v.kind == VPC
            && v.stack_id == NATIVE
            && t.id
                .strip_prefix("rtb-")
                .is_some_and(|s| matches!(s.len(), 8 | 17) && hex(s))
            && (t.revision == 1 || t.revision == 2 && v.main_route_repair.is_some()),
    )?;
    if t.id == main_table(&v.region, &v.id) {
        return require(t.id == v.main_route_table_id);
    }
    declared.unclaimed(tx, &v.region, &t.id)?;
    require(
        t.cidr
            == if v.main_route_table_id.is_empty() {
                ""
            } else {
                &v.cidr
            }
            && t.tags.as_ref().is_none_or(|tags| {
                tags.len() <= 50
                    && tags.iter().all(|(k, v)| {
                        !k.is_empty()
                            && k.len() <= 128
                            && v.len() <= 256
                            && !k.to_ascii_lowercase().starts_with("aws:")
                    })
            }),
    )
}
pub(super) fn acl(
    tx: &Transaction<'_>,
    v: &Network,
    declared: &Declarations,
) -> Result<Option<String>> {
    let bindings: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_ec2_native_acl_associations WHERE region=? AND vpc_id=?)",
        [&v.region, &v.id],
        |r| r.get(0),
    )?;
    require(!bindings)?;
    let row: Option<(String, String)> = tx
        .query_row(
            "SELECT acl_id,profile FROM aws_ec2_native_acl_defaults WHERE region=? AND vpc_id=?",
            [&v.region, &v.id],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?;
    if let Some((id, profile)) = row {
        require(
            profile == PROFILE
                && id == default_acl(&v.region, &v.id)
                && !v.main_route_table_id.is_empty()
                && read(tx, &v.region, &id)?.is_none(),
        )?;
        declared.unclaimed(tx, &v.region, &id)?;
        return Ok(Some(id));
    }
    Ok(None)
}
pub(super) fn dependents(tx: &Transaction<'_>, v: &Network, ignore_main: bool) -> Result<bool> {
    let mut stmt = tx.prepare(
        "SELECT id FROM aws_ec2_network_resources WHERE region=? AND id<>? ORDER BY id LIMIT 1001",
    )?;
    let mut any = false;
    for (n, id) in stmt
        .query_map([&v.region, &v.id], |r| r.get::<_, String>(0))?
        .enumerate()
    {
        require(n < 1000)?;
        let other = load(tx, &v.region, &id?)?;
        if !ignore_main || other.id != v.main_route_table_id {
            any |= other.vpc_id == v.id
                || !v.main_route_table_id.is_empty()
                    && other.route_table_id == v.main_route_table_id;
        }
    }
    Ok(any)
}
pub(super) fn retired(tx: &Transaction<'_>, v: &Network) -> Result<()> {
    if v.main_route_table_id.is_empty() {
        return Ok(());
    }
    let declared = Declarations::new(tx, &v.region)?;
    for id in [
        &v.id,
        &v.main_route_table_id,
        &main_id("rtbassoc-", &v.region, &v.id),
    ] {
        declared.unclaimed(tx, &v.region, id)?;
        require(read(tx, &v.region, id)?.is_none())?;
    }
    require(!dependents(tx, v, false)?)
}
