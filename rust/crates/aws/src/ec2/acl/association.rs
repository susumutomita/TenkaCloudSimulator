//! A replacement retains exactly one previous ID. Its only valid use is to
//! retry the same change, after rechecking both resource permissions.
use super::*;
use subnet::acl::binding;
const SELECT: &str = "SELECT subnet_id,vpc_id,COALESCE(custom_acl_id,''),association_id,COALESCE(previous_id,''),generation FROM aws_ec2_native_acl_associations";
#[derive(Clone, PartialEq)]
pub(super) struct Binding {
    pub subnet: String,
    vpc: String,
    pub custom: String,
    pub id: String,
    previous: String,
    generation: i64,
}
impl Binding {
    fn from_row(r: &rusqlite::Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            subnet: r.get(0)?,
            vpc: r.get(1)?,
            custom: r.get(2)?,
            id: r.get(3)?,
            previous: r.get(4)?,
            generation: r.get(5)?,
        })
    }
    fn valid(&self, region: &str) -> bool {
        let n = self.generation;
        n > 0
            && valid(&self.vpc, "vpc-")
            && valid(&self.subnet, "subnet-")
            && (self.custom.is_empty() || valid(&self.custom, "acl-"))
            && self.id == binding(region, &self.subnet, n)
            && self.id != self.previous
            && if n == 1 {
                self.previous.is_empty()
            } else {
                self.previous == binding(region, &self.subnet, n - 1)
            }
    }
    pub fn acl<'a>(&'a self, default: &'a str) -> &'a str {
        if self.custom.is_empty() {
            default
        } else {
            &self.custom
        }
    }
}
pub(super) fn denied() -> Failure {
    Failure::denied(
        "UnauthorizedOperation",
        "The selected identity cannot change this network ACL association.",
    )
}
fn stale(admin: bool) -> Failure {
    if admin {
        Failure::invalid(
            "InvalidAssociationID.NotFound",
            "The association is not current in this region. Refresh its saved state.",
        )
    } else {
        denied()
    }
}
fn resolve(tx: &Transaction<'_>, auth: &Access<'_>, id: &str) -> Result<Binding> {
    let mut stmt = tx.prepare(&format!(
        "{SELECT} WHERE region=? AND (association_id=? OR previous_id=?) LIMIT 2"
    ))?;
    let mut rows = stmt.query([auth.region, id, id])?;
    let row = rows.next()?.ok_or_else(|| stale(auth.admin))?;
    let invalid = || {
        if auth.admin {
            Failure::internal()
        } else {
            denied()
        }
    };
    let current = Binding::from_row(row).map_err(|_| invalid())?;
    if !current.valid(auth.region) || rows.next()?.is_some() {
        return Err(invalid());
    }
    auth.grant(LINK, "subnet", &current.subnet, false)?;
    Ok(current)
}
#[derive(PartialEq)]
pub(super) struct Cohort {
    pub default: String,
    pub bindings: BTreeMap<String, Binding>,
}
pub(super) type Coverage = Option<BTreeMap<String, Vec<String>>>;
fn inventory(tx: &Transaction<'_>, region: &str) -> Result<BTreeMap<String, Vec<String>>> {
    let mut all = BTreeMap::<String, Vec<String>>::new();
    let mut stmt=tx.prepare("SELECT id FROM aws_ec2_network_resources WHERE region=? AND kind='AWS::EC2::Subnet' AND stack_id=? ORDER BY id LIMIT 1001")?;
    for (i, id) in stmt
        .query_map([region, NATIVE], |r| r.get::<_, String>(0))?
        .enumerate()
    {
        require(i < 1000)?;
        let row = store::load(tx, region, &id?)?;
        all.entry(row.vpc_id).or_default().push(row.id);
    }
    Ok(all)
}
fn default_id(tx: &Transaction<'_>, region: &str, vpc: &str, d: &Declarations) -> Result<String> {
    let marker: Option<(String, String)> = tx
        .query_row(
            "SELECT acl_id,profile FROM aws_ec2_native_acl_defaults WHERE region=? AND vpc_id=?",
            [region, vpc],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?;
    let Some((id, profile)) = marker else {
        return Ok(String::new());
    };
    require(
        valid(vpc, "vpc-")
            && profile == "ipv4-default-v1"
            && id == default_acl(region, vpc)
            && store::read(tx, region, &id)?.is_none(),
    )?;
    let parent = store::load(tx, region, vpc)?;
    require(
        parent.kind == VPC && parent.stack_id == NATIVE && !parent.main_route_table_id.is_empty(),
    )?;
    store::verify_main(tx, &parent, d)?;
    d.unclaimed(tx, region, vpc)?;
    d.unclaimed(tx, region, &id)?;
    Ok(id)
}
fn same_vpc() -> Failure {
    bad("The network ACL and subnet must be in the same VPC.")
}
fn target(tx: &Transaction<'_>, region: &str, vpc: &str, id: &str, d: &Declarations) -> Result<()> {
    if let Some(other) = lifecycle::marker(tx, region, id)? {
        require(other != vpc && default_id(tx, region, &other, d)? == id)?;
        return Err(same_vpc());
    }
    let row = read(tx, region, id)?;
    if row.vpc_id != vpc {
        return Err(same_vpc());
    }
    d.unclaimed(tx, region, id)
}
pub(super) fn cohort(
    tx: &Transaction<'_>,
    region: &str,
    vpc: &str,
    d: &Declarations,
    coverage: &mut Coverage,
) -> Result<Cohort> {
    let default = default_id(tx, region, vpc, d)?;
    let mut bindings = BTreeMap::new();
    let mut ids = BTreeSet::new();
    let mut custom = BTreeSet::new();
    let mut stmt = tx.prepare(&format!(
        "{SELECT} WHERE region=? AND vpc_id=? ORDER BY subnet_id LIMIT 1001"
    ))?;
    for row in stmt.query_map([region, vpc], Binding::from_row)? {
        let b = row?;
        require(!default.is_empty() && bindings.len() < 1000 && b.valid(region) && b.vpc == vpc)?;
        for key in [&b.id, &b.previous].into_iter().filter(|s| !s.is_empty()) {
            d.unclaimed(tx, region, key)?;
            require(ids.insert(key.clone()) && store::read(tx, region, key)?.is_none())?;
        }
        let saved = store::load(tx, region, &b.subnet)?;
        require(
            saved.vpc_id == vpc && saved.kind == "AWS::EC2::Subnet" && saved.stack_id == NATIVE,
        )?;
        subnet::readback(tx, &saved)?;
        d.unclaimed(tx, region, &b.subnet)?;
        if !b.custom.is_empty() && custom.insert(b.custom.clone()) {
            target(tx, region, vpc, &b.custom, d).map_err(|_| Failure::internal())?;
        }
        require(bindings.insert(b.subnet.clone(), b).is_none())?;
    }
    if !default.is_empty() {
        if coverage.is_none() {
            *coverage = Some(inventory(tx, region)?);
        }
        if let Some(subnets) = coverage.as_ref().and_then(|m| m.get(vpc)) {
            require(subnets.iter().all(|id| bindings.contains_key(id)))?;
        }
    }
    Ok(Cohort { default, bindings })
}
impl Cohort {
    pub fn references(&self, tx: &Transaction<'_>, region: &str, id: &str) -> Result<usize> {
        let count = self.bindings.values().filter(|b| b.custom == id).count();
        let indexed:i64=tx.query_row("SELECT count(*) FROM aws_ec2_native_acl_associations WHERE region=? AND custom_acl_id=?",[region,id],|r|r.get(0))?;
        require(usize::try_from(indexed).ok() == Some(count))?;
        Ok(count)
    }
}
pub(super) fn replace(tx: &Transaction<'_>, q: &Query, auth: &Access<'_>) -> Result<String> {
    auth.grant(LINK, "network-acl", &q.id, false)?;
    let region = auth.region;
    let current = resolve(tx, auth, &q.association)?;
    let d = Declarations::new(tx, region)?;
    let mut before = cohort(tx, region, &current.vpc, &d, &mut None)?;
    require(!before.default.is_empty() && before.bindings.get(&current.subnet) == Some(&current))?;
    let same = current.acl(&before.default) == q.id;
    if current.id != q.association && (current.previous != q.association || !same) {
        return Err(stale(auth.admin));
    }
    let custom = if before.default == q.id {
        None
    } else {
        if !same {
            target(tx, region, &current.vpc, &q.id, &d)?;
        }
        Some(q.id.as_str())
    };
    for id in [Some(current.custom.as_str()), custom]
        .into_iter()
        .flatten()
        .filter(|s| !s.is_empty())
    {
        before.references(tx, region, id)?;
    }
    let result = |id: &str| format!("<newAssociationId>{id}</newAssociationId>");
    if same {
        return Ok(result(&current.id));
    }
    let generation = current
        .generation
        .checked_add(1)
        .ok_or_else(Failure::internal)?;
    let id = binding(region, &current.subnet, generation);
    d.unclaimed(tx, region, &id)?;
    require(!tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_ec2_native_acl_associations WHERE region=? AND (association_id=? OR previous_id=?))",[region,&id,&id],|r|r.get::<_,bool>(0))?)?;
    let changes = tx.total_changes();
    require(tx.execute("UPDATE aws_ec2_native_acl_associations SET custom_acl_id=?,association_id=?,previous_id=?,generation=?
 WHERE region=? AND subnet_id=? AND vpc_id=? AND association_id=? AND generation=?
 AND COALESCE(custom_acl_id,'')=? AND COALESCE(previous_id,'')=?",
 params![custom,id,current.id,generation,region,current.subnet,current.vpc,current.id,current.generation,current.custom,current.previous])?==1&&tx.total_changes()==changes+1)?;
    let saved = cohort(tx, region, &current.vpc, &d, &mut None)?;
    before.bindings.insert(
        current.subnet.clone(),
        Binding {
            id: id.clone(),
            previous: current.id.clone(),
            custom: custom.unwrap_or_default().into(),
            generation,
            ..current
        },
    );
    require(saved == before)?;
    Ok(result(&id))
}
