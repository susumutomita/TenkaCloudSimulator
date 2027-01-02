use super::*;
use std::fmt::Write;

#[derive(Debug, Clone, Default)]
pub(in crate::ec2) struct Subnet {
    pub id: String,
    pub vpc: String,
    pub cidr: String,
    pub az: String,
    pub zone_id: String,
    pub arn: String,
    pub public_ipv4: Option<bool>,
    pub tags: BTreeMap<String, String>,
    pub ipv6: Vec<(String, String)>,
}
pub(super) fn zone(region: &str, az: &str) -> bool {
    matches!(az.strip_prefix(region), Some("a" | "b" | "c"))
}
fn zone_id(region: &str, az: &str) -> String {
    if az.is_empty() {
        return String::new();
    }
    let words = region
        .replace("north", "n")
        .replace("south", "s")
        .replace("east", "e")
        .replace("west", "w")
        .replace("central", "c")
        .replace('-', "");
    let n = "abc"
        .find(az.strip_prefix(region).unwrap_or(az))
        .map_or(0, |n| n + 1);
    format!("{words}-az{n}")
}
impl Subnet {
    fn new(v: &Network, native: bool) -> Self {
        Self {
            id: v.id.clone(),
            vpc: v.vpc_id.clone(),
            cidr: v.cidr.clone(),
            az: v.availability_zone.clone(),
            zone_id: zone_id(&v.region, &v.availability_zone),
            arn: arn(&v.region, "subnet", &v.id),
            public_ipv4: native.then_some(v.public_ip),
            tags: v.tags.clone().unwrap_or_default(),
            ipv6: vec![],
        }
    }
    pub(super) fn xml(&self) -> String {
        let mut out = format!(
            "<subnetId>{}</subnetId><subnetArn>{}</subnetArn><ownerId>000000000000</ownerId><vpcId>{}</vpcId><cidrBlock>{}</cidrBlock><state>available</state>",
            escape(&self.id),
            escape(&self.arn),
            escape(&self.vpc),
            escape(&self.cidr)
        );
        if !self.az.is_empty() {
            let _ = write!(
                out,
                "<availabilityZone>{}</availabilityZone><availabilityZoneId>{}</availabilityZoneId>",
                escape(&self.az),
                escape(&self.zone_id)
            );
        }
        out.push_str("<defaultForAz>false</defaultForAz><ipv6Native>false</ipv6Native><ipv6CidrBlockAssociationSet>");
        for (id, block) in &self.ipv6 {
            let _ = write!(
                out,
                "<item><associationId>{}</associationId><ipv6CidrBlock>{}</ipv6CidrBlock><ipv6CidrBlockState><state>associated</state></ipv6CidrBlockState><ipv6AddressAttribute>public</ipv6AddressAttribute><ipSource>amazon</ipSource></item>",
                escape(id),
                escape(block)
            );
        }
        out.push_str("</ipv6CidrBlockAssociationSet>");
        if let Some(v) = self.public_ipv4 {
            let _ = write!(
                out,
                "<simulatorManagedBy>ec2</simulatorManagedBy><mapPublicIpOnLaunch>{v}</mapPublicIpOnLaunch>"
            );
        }
        out.push_str("<tagSet>");
        for (k, v) in &self.tags {
            let _ = write!(
                out,
                "<item><key>{}</key><value>{}</value></item>",
                escape(k),
                escape(v)
            );
        }
        out.push_str("</tagSet>");
        out
    }
}
pub(in crate::ec2) fn list(items: &[Subnet], next: &str) -> String {
    let mut out = "<subnetSet>".to_string();
    for s in items {
        let _ = write!(out, "<item>{}</item>", s.xml());
    }
    out.push_str("</subnetSet>");
    if !next.is_empty() {
        let _ = write!(out, "<nextToken>{}</nextToken>", escape(next));
    }
    out
}
pub(super) fn tags_valid(r: &Network) -> bool {
    let valid = |s: &str| {
        s.chars().all(|c| {
            matches!(c, '\t' | '\n' | '\r') || c >= ' ' && !matches!(c, '\u{fffe}' | '\u{ffff}')
        })
    };
    r.tags.as_ref().is_none_or(|m| {
        m.len() <= 50
            && m.iter().all(|(k, v)| {
                !k.is_empty()
                    && k.len() <= 128
                    && v.len() <= 256
                    && !k.to_ascii_lowercase().starts_with("aws:")
                    && valid(k)
                    && valid(v)
            })
    })
}

pub(in crate::ec2) fn readback(tx: &Transaction<'_>, v: &Network) -> Result<Subnet> {
    validate_range(tx, v, false)
}
pub(super) fn validate_range(tx: &Transaction<'_>, v: &Network, creating: bool) -> Result<Subnet> {
    require(
        v.kind == KIND
            && v.stack_id == NATIVE
            && valid_id(&v.id, "subnet-")
            && valid_id(&v.vpc_id, "vpc-")
            && zone(&v.region, &v.availability_zone)
            && v.revision > 0
            && tags_valid(v),
    )?;
    let unclaimed = |id: &str| -> Result<()> {
        require(!tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_cfn_ownership WHERE namespace=? AND physical_id=?)",
            params![format!("ec2-network:{}", v.region), id],
            |row| row.get::<_, bool>(0),
        )?)
    };
    unclaimed(&v.id)?;
    let parent = store::read(tx, &v.region, &v.vpc_id)?
        .filter(|p| p.kind == "AWS::EC2::VPC")
        .ok_or_else(|| {
            Failure::invalid(
                "InvalidVpcID.NotFound",
                "The VPC does not exist in this region.",
            )
        })?;
    if parent.stack_id != NATIVE {
        return Err(Failure::invalid(
            "UnsupportedOperation",
            "CloudFormation owns this VPC; native subnet writes do not change its stack.",
        ));
    }
    unclaimed(&v.vpc_id)?;
    require(
        subnet_prefix(&parent.cidr).as_ref() == Some(&parent.cidr)
            && subnet_prefix(&v.cidr).as_ref() == Some(&v.cidr),
    )?;
    let mut stmt =
        tx.prepare("SELECT block FROM aws_ec2_cidr_blocks WHERE region=? AND vpc=? AND subnet=''")?;
    let mut inside = contains(&parent.cidr, &v.cidr);
    for b in stmt.query_map([&v.region, &v.vpc_id], |row| row.get::<_, String>(0))? {
        let block = b?;
        require(prefix(&block).is_some() || catalog_state::v6(&block).is_some())?;
        inside |= contains(&block, &v.cidr);
    }
    if !inside {
        if !creating {
            return Err(Failure::internal());
        }
        return Err(Failure::invalid(
            "InvalidSubnet.Range",
            "The subnet lies outside its VPC.",
        ));
    }
    Ok(Subnet::new(v, true))
}

pub(in crate::ec2) fn describe(tx: &Transaction<'_>, region: &str) -> Result<Vec<Subnet>> {
    let mut out = Vec::new();
    let mut stmt = tx.prepare(
        "SELECT o.physical_id,o.stack_id,s.document
             FROM aws_cfn_ownership o
             JOIN aws_cfn_stacks s ON s.id=o.stack_id
             WHERE o.namespace=? AND o.kind=? AND s.region=?
             ORDER BY o.physical_id LIMIT 1001",
    )?;
    let mut rows = stmt.query(params![format!("ec2-network:{region}"), KIND, region])?;
    while let Some(row) = rows.next()? {
        let id: String = row.get(0)?;
        let owner: String = row.get(1)?;
        let doc: crate::cfn::records::Record =
            serde_json::from_str(&row.get::<_, String>(2)?).map_err(|_| Failure::internal())?;
        require(
            out.len() < 1000
                && doc.id == owner
                && doc.region == region
                && doc
                    .resources
                    .iter()
                    .filter(|r| r.kind == KIND && r.physical_id == id)
                    .count()
                    == 1,
        )?;
        let v = store::load(tx, region, &id)?;
        require(v.stack_id == owner && v.kind == KIND)?;
        out.push(Subnet::new(&v, false));
    }
    for v in store::native_rows(tx, region)? {
        if v.kind == KIND {
            require(out.len() < 1000)?;
            out.push(readback(tx, &v).map_err(|_| Failure::internal())?);
        }
    }
    let blocks = store::catalog::blocks(tx, region)?;
    for subnet in &mut out {
        for b in blocks.iter().filter(|b| b.subnet == subnet.id) {
            subnet.ipv6.push((b.id.clone(), b.block.clone()));
        }
    }
    out.sort_by(|a, b| a.id.cmp(&b.id));
    Ok(out)
}

/// A subnet of the account as another provider of this simulator sees it.
pub struct LocalSubnet {
    pub id: String,
    pub name: String,
    pub cidr: String,
    pub zone: String,
    pub zone_id: String,
    pub vpc: String,
    pub vpc_cidr: String,
}

/// The subnets that the EC2 API made in a Region, without those of stacks.
pub(in crate::ec2) fn local(tx: &Transaction<'_>, region: &str) -> Result<Vec<LocalSubnet>> {
    store::native_rows(tx, region)?
        .iter()
        .filter(|row| row.kind == KIND)
        .map(|row| {
            let mut subnet = readback(tx, row)?;
            Ok(LocalSubnet {
                name: subnet.tags.remove("Name").unwrap_or_default(),
                vpc_cidr: store::load(tx, region, &subnet.vpc)?.cidr,
                id: subnet.id,
                cidr: subnet.cidr,
                zone: subnet.az,
                zone_id: subnet.zone_id,
                vpc: subnet.vpc,
            })
        })
        .collect()
}
