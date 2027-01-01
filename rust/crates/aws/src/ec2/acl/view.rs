//! Per-request cache of validated ACL cohorts. Even a filtered describe
//! checks each requested ACL before applying the filter.
use super::*;
use association::{Cohort, Coverage};
use std::net::IpAddr;
fn ipv6(tx: &Transaction<'_>, region: &str, vpc: &str) -> Result<bool> {
    let mut stmt = tx.prepare(
        "SELECT block FROM aws_ec2_cidr_blocks WHERE region=? AND vpc=? AND subnet='' ORDER BY seq",
    )?;
    let mut found = false;
    for raw in stmt.query_map([region, vpc], |row| row.get::<_, String>(0))? {
        let raw = raw?;
        let (addr, prefix) = raw.split_once('/').ok_or_else(Failure::internal)?;
        let ip: IpAddr = addr.parse().map_err(|_| Failure::internal())?;
        let n: u8 = prefix.parse().map_err(|_| Failure::internal())?;
        require(n.to_string() == prefix && n <= if ip.is_ipv4() { 32 } else { 128 })?;
        found |= ip.is_ipv6();
    }
    Ok(found)
}
struct Projection {
    cohort: Cohort,
    ipv6: bool,
}
struct View<'a, 'db> {
    tx: &'a Transaction<'db>,
    region: &'a str,
    declared: Declarations,
    coverage: Coverage,
    cohorts: BTreeMap<String, Projection>,
}
impl<'a, 'db> View<'a, 'db> {
    fn new(tx: &'a Transaction<'db>, region: &'a str) -> Result<Self> {
        Ok(Self {
            tx,
            region,
            declared: Declarations::new(tx, region)?,
            coverage: None,
            cohorts: BTreeMap::new(),
        })
    }
    fn projection(&mut self, vpc: &str) -> Result<&Projection> {
        if !self.cohorts.contains_key(vpc) {
            let cohort = association::cohort(
                self.tx,
                self.region,
                vpc,
                &self.declared,
                &mut self.coverage,
            )
            .map_err(|_| Failure::internal())?;
            self.cohorts.insert(
                vpc.into(),
                Projection {
                    cohort,
                    ipv6: ipv6(self.tx, self.region, vpc)?,
                },
            );
        }
        self.cohorts.get(vpc).ok_or_else(Failure::internal)
    }
    fn custom(&mut self, row: &Network, detached: bool) -> Result<String> {
        let (tx, region) = (self.tx, self.region);
        self.declared.unclaimed(tx, region, &row.vpc_id)?;
        self.declared.unclaimed(tx, region, &row.id)?;
        let p = self.projection(&row.vpc_id)?;
        let count = p.cohort.references(tx, region, &row.id)?;
        if detached && count > 0 {
            return Err(Failure::invalid(
                "DependencyViolation",
                "The network ACL still has a subnet association.",
            ));
        }
        Ok(render(&row.id, &row.vpc_id, p, Some(row)))
    }
    fn record(&mut self, id: &str) -> Result<(String, String)> {
        if let Some(vpc) = lifecycle::marker(self.tx, self.region, id)? {
            let p = self.projection(&vpc)?;
            require(p.cohort.default == id)?;
            let xml = render(id, &vpc, p, None);
            return Ok((vpc, xml));
        }
        let row = read(self.tx, self.region, id)?;
        let xml = self.custom(&row, false)?;
        Ok((row.vpc_id, xml))
    }
    fn subnet(&mut self, id: &str) -> Result<String> {
        if let Some(row) = store::read(self.tx, self.region, id)?
            .filter(|r| r.kind == "AWS::EC2::Subnet" && r.stack_id == NATIVE)
        {
            subnet::readback(self.tx, &row)?;
            let c = &self.projection(&row.vpc_id)?.cohort;
            if !c.default.is_empty() {
                let b = c.bindings.get(id).ok_or_else(Failure::internal)?;
                return Ok(b.acl(&c.default).into());
            }
        }
        require(!self.tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_ec2_native_acl_associations WHERE region=? AND subnet_id=?)",[self.region,id],|r|r.get::<_,bool>(0))?)?;
        Ok(String::new())
    }
    fn ids(&self) -> Result<BTreeSet<String>> {
        let mut ids = BTreeSet::new();
        let mut stmt = self.tx.prepare(
            "SELECT id FROM aws_ec2_network_resources WHERE region=?1 AND stack_id=?2 AND kind=?3
 UNION ALL SELECT acl_id FROM aws_ec2_native_acl_defaults WHERE region=?1 LIMIT 1001",
        )?;
        for id in stmt.query_map([self.region, NATIVE, KIND], |r| r.get(0))? {
            require(ids.len() < 1000 && ids.insert(id?))?;
        }
        Ok(ids)
    }
}
fn render(id: &str, vpc: &str, p: &Projection, row: Option<&Network>) -> String {
    let default = row.is_none();
    let mut out = format!(
        "<networkAclId>{id}</networkAclId><vpcId>{vpc}</vpcId><ownerId>000000000000</ownerId><default>{default}</default>"
    );
    entry::xml(
        &mut out,
        row.and_then(|r| r.native_acl_rules.as_ref()),
        default,
        p.ipv6,
    );
    out.push_str("<associationSet>");
    let mut mode = if default { "default" } else { "detached" };
    for b in p
        .cohort
        .bindings
        .values()
        .filter(|b| b.acl(&p.cohort.default) == id)
    {
        if !default {
            mode = "attached";
        }
        let _ = write!(
            out,
            "<item><networkAclAssociationId>{}</networkAclAssociationId><networkAclId>{id}</networkAclId><subnetId>{}</subnetId></item>",
            b.id, b.subnet
        );
    }
    out.push_str("</associationSet><tagSet>");
    if let Some(tags) = row.and_then(|r| r.tags.as_ref()) {
        for (k, v) in tags {
            let _ = write!(
                out,
                "<item><key>{}</key><value>{}</value></item>",
                escape(k),
                escape(v)
            );
        }
    }
    let _ = write!(
        out,
        "</tagSet><simulatorNetworkAclMode>{mode}-config-only</simulatorNetworkAclMode>"
    );
    out
}
pub(super) fn custom(tx: &Transaction<'_>, row: &Network, detached: bool) -> Result<String> {
    View::new(tx, &row.region)?.custom(row, detached)
}
pub(super) fn describe(tx: &Transaction<'_>, region: &str, q: &Query) -> Result<String> {
    let mut view = View::new(tx, region)?;
    let mut ids = q.ids.clone();
    let subnet = if q.subnet.is_empty() {
        if ids.is_empty() {
            ids = view.ids()?;
        }
        None
    } else {
        let selected = view.subnet(&q.subnet)?;
        if ids.is_empty() && !selected.is_empty() {
            ids.insert(selected.clone());
        }
        Some(selected)
    };
    let mut out = String::from("<networkAclSet>");
    for id in ids {
        let (vpc, xml) = view.record(&id)?;
        if subnet.as_ref().is_none_or(|s| s == &id) && (q.vpcs.is_empty() || q.vpcs.contains(&vpc))
        {
            let _ = write!(out, "<item>{xml}</item>");
        }
    }
    out.push_str("</networkAclSet>");
    Ok(out)
}
