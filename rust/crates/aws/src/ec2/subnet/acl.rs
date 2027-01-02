//! Legacy VPCs have no marker. In a marked VPC every native subnet
//! must have exactly one association, including any handoff from Go.
use super::*;
use std::collections::BTreeSet;
use store::ownership::{default_acl, derived, verify_main};

pub(super) fn marked(tx: &Transaction<'_>, r: &Network) -> Result<bool> {
    Ok(tx.query_row(
        "SELECT EXISTS(SELECT 1
             FROM aws_ec2_native_acl_defaults
             WHERE region=? AND vpc_id=?)",
        [&r.region, &r.vpc_id],
        |row| row.get(0),
    )?)
}
pub(super) fn absent(tx: &Transaction<'_>, r: &Network) -> Result<()> {
    require(!tx.query_row(
        "SELECT EXISTS(SELECT 1
             FROM aws_ec2_native_acl_associations
             WHERE region=? AND subnet_id=?)",
        [&r.region, &r.id],
        |row| row.get::<_, bool>(0),
    )?)
}
pub(in crate::ec2) fn binding(region: &str, id: &str, n: i64) -> String {
    derived(
        "aclassoc-",
        format!("tenkacloud/ec2/native-acl/v1\0aclassoc-\0{region}\0{id}\0{n}"),
    )
}

fn check_custom(tx: &Transaction<'_>, r: &Network, id: &str) -> Result<()> {
    let v = store::load(tx, &r.region, id)?;
    require(
        valid_id(id, "acl-")
            && v.kind == "AWS::EC2::NetworkAcl"
            && v.stack_id == NATIVE
            && v.vpc_id == r.vpc_id
            && v.subnet_id.is_empty()
            && v.gateway_id.is_empty()
            && v.route_table_id.is_empty()
            && v.cidr.is_empty()
            && v.availability_zone.is_empty()
            && v.description.is_empty()
            && !v.dns_hostnames
            && !v.dns_support
            && !v.public_ip
            && !v.route_enabled
            && v.ingress.as_ref().is_none_or(Vec::is_empty)
            && (v.native_acl_rules.is_some() || v.revision == 1)
            && read::tags_valid(&v),
    )
}

// Return the selected subnet's generation only after checking all sibling
// associations against the independent rows and CloudFormation declarations.
fn verify(tx: &Transaction<'_>, r: &Network, marked: bool) -> Result<Option<i64>> {
    let region = &r.region;
    let declared = Declarations::new(tx, region)?;
    let vpc = &r.vpc_id;
    let marker: Option<(String, String)> = tx
        .query_row(
            "SELECT acl_id,profile FROM aws_ec2_native_acl_defaults WHERE region=? AND vpc_id=?",
            [region, vpc],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .optional()?;
    require(marker.is_some() == marked)?;
    if let Some((id, profile)) = marker {
        require(
            profile == "ipv4-default-v1"
                && id == default_acl(region, vpc)
                && store::read(tx, region, &id)?.is_none(),
        )?;
        let parent = store::load(tx, region, vpc)?;
        require(
            parent.kind == "AWS::EC2::VPC"
                && parent.stack_id == NATIVE
                && !parent.main_route_table_id.is_empty(),
        )?;
        verify_main(tx, &parent, &declared)?;
        declared.unclaimed(tx, region, &id)?;
    }
    let mut stmt=tx.prepare("SELECT subnet_id,COALESCE(custom_acl_id,''),association_id,COALESCE(previous_id,''),generation
             FROM aws_ec2_native_acl_associations
             WHERE region=? AND vpc_id=?
             ORDER BY subnet_id LIMIT 1001")?;
    let mut rows = stmt.query([region, vpc])?;
    let mut bindings = BTreeSet::new();
    let mut ids = BTreeSet::new();
    let mut found = None;
    while let Some(row) = rows.next()? {
        let subnet: String = row.get(0)?;
        let custom: String = row.get(1)?;
        let id: String = row.get(2)?;
        let previous: String = row.get(3)?;
        let n: i64 = row.get(4)?;
        require(
            marked
                && bindings.len() < 1000
                && bindings.insert(subnet.clone())
                && n > 0
                && id == binding(region, &subnet, n)
                && if n == 1 {
                    previous.is_empty()
                } else {
                    previous == binding(region, &subnet, n - 1)
                },
        )?;
        for name in [id, previous].into_iter().filter(|v| !v.is_empty()) {
            declared.unclaimed(tx, region, &name)?;
            require(store::read(tx, region, &name)?.is_none() && ids.insert(name))?;
        }
        if !custom.is_empty() {
            declared.unclaimed(tx, region, &custom)?;
            check_custom(tx, r, &custom)?;
        }
        let saved = store::load(tx, region, &subnet)?;
        require(saved.vpc_id == *vpc)?;
        readback(tx, &saved)?;
        declared.unclaimed(tx, region, &subnet)?;
        if subnet == r.id {
            found = Some(n);
        }
    }
    if marked {
        let mut stmt = tx.prepare(
            "SELECT id
             FROM aws_ec2_network_resources
             WHERE region=?
             AND kind=? AND stack_id=?
             ORDER BY id LIMIT 1001",
        )?;
        for (index, id) in stmt
            .query_map([region.as_str(), KIND, NATIVE], |row| {
                row.get::<_, String>(0)
            })?
            .enumerate()
        {
            let v = store::load(tx, region, &id?)?;
            require(index < 1000 && (v.vpc_id != *vpc || bindings.contains(&v.id)))?;
        }
        require(found.is_some())?;
    } else {
        absent(tx, r)?;
    }
    Ok(found)
}
pub(super) fn bind(tx: &Transaction<'_>, r: &Network, marked: bool) -> Result<()> {
    if marked {
        let id = binding(&r.region, &r.id, 1);
        let used: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1
             FROM aws_ec2_native_acl_associations
             WHERE region=?1
             AND (association_id=?2 OR previous_id=?2))",
            [&r.region, &id],
            |row| row.get(0),
        )?;
        require(!used&&tx.execute("INSERT INTO aws_ec2_native_acl_associations(region,subnet_id,vpc_id,association_id,generation)
             VALUES(?,?,?,?,1)",params![r.region,r.id,r.vpc_id,id])?==1)?;
    }
    require(verify(tx, r, marked)? == marked.then_some(1))
}
pub(super) fn unbind(tx: &Transaction<'_>, r: &Network, marked: bool) -> Result<()> {
    if let Some(n) = verify(tx, r, marked)? {
        require(
            tx.execute(
                "DELETE
             FROM aws_ec2_native_acl_associations
             WHERE region=? AND subnet_id=? AND vpc_id=? AND association_id=? AND generation=?",
                params![r.region, r.id, r.vpc_id, binding(&r.region, &r.id, n), n],
            )? == 1,
        )?;
    }
    absent(tx, r)
}
