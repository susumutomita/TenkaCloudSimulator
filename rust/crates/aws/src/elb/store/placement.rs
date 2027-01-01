use super::*;
use crate::ec2;
fn resolve(tx: &Transaction<'_>, lb: &mut LoadBalancer) -> Result<()> {
    if lb.subnets.is_empty() {
        return Err(config("A load balancer needs a subnet."));
    }
    if lb.subnets.len() < 2 && lb.kind != "network" {
        return Err(config(
            "An application load balancer needs at least two subnets in distinct Availability Zones.",
        ));
    }
    lb.vpc_id.clear();
    lb.subnet_zones.clear();
    let native = lb.stack_id.is_empty();
    for id in &lb.subnets {
        let row = ec2::store::read(tx, &lb.region, id)
            .map_err(|_| internal())?
            .filter(|v| v.kind == "AWS::EC2::Subnet" && (native || v.stack_id == lb.stack_id))
            .ok_or_else(|| err("SubnetNotFound", "A subnet does not exist in this region."))?;
        let (vpc, zone) = if native {
            if row.stack_id != "ec2:native" {
                return Err(err(
                    "InvalidSubnet",
                    "Placement requires EC2-managed subnets.",
                ));
            }
            ec2::elb_subnet(tx, &row).map_err(|_| internal())?
        } else {
            (row.vpc_id, row.availability_zone)
        };
        if !lb.vpc_id.is_empty() && lb.vpc_id != vpc || lb.subnet_zones.values().any(|z| z == &zone)
        {
            return Err(err(
                "InvalidSubnet",
                "Use one subnet per Availability Zone in a single VPC.",
            ));
        }
        lb.vpc_id = vpc;
        lb.subnet_zones.insert(id.clone(), zone);
    }
    if lb.security_groups.is_empty() && lb.kind != "network" {
        return Err(err(
            "InvalidSecurityGroup",
            "Specify an EC2-managed security group. Local VPCs have no default security group.",
        ));
    }
    for id in &lb.security_groups {
        if native {
            let missing = || {
                err(
                    "InvalidSecurityGroup",
                    "A security group does not belong to the selected native VPC.",
                )
            };
            let vpc = ec2::elb_group(tx, &lb.region, id).map_err(|e| {
                if matches!(
                    e.code.as_str(),
                    "InvalidGroup.NotFound" | "UnsupportedOperation"
                ) {
                    missing()
                } else {
                    internal()
                }
            })?;
            if vpc != lb.vpc_id {
                return Err(missing());
            }
        } else if ec2::store::read(tx, &lb.region, id)
            .map_err(|_| internal())?
            .is_none_or(|v| {
                v.kind != "AWS::EC2::SecurityGroup"
                    || v.stack_id != lb.stack_id
                    || v.vpc_id != lb.vpc_id
            })
        {
            return Err(err(
                "InvalidSecurityGroup",
                "A security group does not belong to the VPC of the stack.",
            ));
        }
    }
    Ok(())
}
fn same(a: &[String], b: &[String]) -> bool {
    let mut a = a.to_vec();
    let mut b = b.to_vec();
    a.sort();
    b.sort();
    a == b
}
// Legacy rows have no verified placement. A retry must not adopt resources
// created later, even if their IDs happen to match historical inputs.
pub(super) fn verify(tx: &Transaction<'_>, lb: &LoadBalancer) -> Result<()> {
    let ids = strings(
        tx,
        "SELECT CASE WHEN region=? THEN resource_id ELSE '' END FROM aws_elb_placement_refs WHERE alb=?",
        [&lb.region, &lb.arn],
    )?;
    if lb.vpc_id.is_empty() {
        return require(ids.is_empty() && lb.subnet_zones.is_empty());
    }
    let mut resolved = lb.clone();
    resolve(tx, &mut resolved).map_err(|_| internal())?;
    let mut expected = lb.subnets.clone();
    expected.extend_from_slice(&lb.security_groups);
    require(
        resolved.vpc_id == lb.vpc_id
            && resolved.subnet_zones == lb.subnet_zones
            && same(&ids, &expected),
    )
}
pub(crate) fn create_load_balancer(
    tx: &Transaction<'_>,
    host: &dyn Host,
    mut lb: LoadBalancer,
    auth: &mut Authorize<'_>,
) -> Result<LoadBalancer> {
    const OP: &str = "elasticloadbalancing:CreateLoadBalancer";
    if let Some(old) = doc::<LoadBalancer>(
        tx,
        "SELECT document FROM aws_elb_load_balancers WHERE region=? AND name=?",
        [&lb.region, &lb.name],
    )? {
        auth(OP, &old.arn)?;
        if old.kind != lb.kind
            || old.scheme != lb.scheme
            || !same(&old.subnets, &lb.subnets)
            || !same(&old.security_groups, &lb.security_groups)
        {
            return Err(err(
                "DuplicateLoadBalancerName",
                format!(
                    "A load balancer with the same name '{}' exists, but with different settings.",
                    lb.name
                ),
            ));
        }
        verify(tx, &old)?;
        return Ok(old);
    }
    if lb.id.is_empty() {
        lb.id = id(host)?;
    }
    lb.arn = load_balancer_arn(&lb.region, &lb.name, &lb.id, &lb.kind);
    auth(OP, &lb.arn)?;
    add_tags(auth, &lb.arn, &lb.tags)?;
    if tx.query_row(
        "SELECT count(*) FROM aws_elb_load_balancers WHERE region=?",
        [&lb.region],
        |r| r.get::<_, i64>(0),
    )? >= 50
    {
        return Err(err(
            "TooManyLoadBalancers",
            "This local region supports at most 50 load balancers.",
        ));
    }
    resolve(tx, &mut lb)?;
    lb.dns_name = dns_name(&lb);
    lb.created = now(host)?;
    let data = encode(&lb);
    tx.execute(
        "INSERT INTO aws_elb_load_balancers(arn,region,name,document) VALUES(?,?,?,?)",
        params![lb.arn, lb.region, lb.name, data],
    )?;
    for resource in lb.subnets.iter().chain(&lb.security_groups) {
        tx.execute(
            "INSERT INTO aws_elb_placement_refs(alb,region,resource_id) VALUES(?,?,?)",
            [&lb.arn, &lb.region, resource],
        )?;
    }
    let stored=doc(tx,"SELECT document FROM aws_elb_load_balancers WHERE arn=? AND region=? AND name=? AND document=?",[&lb.arn,&lb.region,&lb.name,&data])?.ok_or_else(internal)?;
    verify(tx, &stored)?;
    Ok(stored)
}
pub(crate) fn delete_load_balancer(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    key: &str,
    auth: &mut Authorize<'_>,
) -> Result<()> {
    arn(region, key, "load balancer")?;
    auth("elasticloadbalancing:DeleteLoadBalancer", key)?;
    if load_balancer(tx, region, key)?.is_none() {
        return Ok(());
    }
    if tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_elb_targets WHERE function_arn=?)",
        [key],
        |r| r.get::<_, bool>(0),
    )? {
        return Err(err(
            "ResourceInUse",
            "This load balancer is registered as a target; deregister it from all target groups before deleting it.",
        ));
    }
    let targets = linked(tx, key)?;
    tx.execute("DELETE FROM aws_elb_listeners WHERE load_balancer=?", [key])?;
    if let Err(e) = tx.execute("DELETE FROM aws_elb_load_balancers WHERE arn=?", [key]) {
        if e.sqlite_error().is_some_and(|v| {
            v.extended_code.get() == rusqlite::ffi::SQLITE_CONSTRAINT_FOREIGNKEY
                || v.extended_code.get() == rusqlite::ffi::SQLITE_CONSTRAINT_TRIGGER
                    && e.to_string().contains("FOREIGN KEY constraint failed")
        }) {
            return Err(err(
                "ResourceInUse",
                "Remove the CloudFront origins, VPC endpoint services and Verified Access endpoints associated with this load balancer before deleting it.",
            ));
        }
        return Err(internal());
    }
    require(!tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_elb_load_balancers WHERE arn=?) OR EXISTS(SELECT 1 FROM aws_elb_placement_refs WHERE alb=?)",[key,key],|r|r.get::<_,bool>(0))?)?;
    for group in targets {
        bump(tx, host, &group)?;
    }
    Ok(())
}
