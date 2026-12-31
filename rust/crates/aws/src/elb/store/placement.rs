use super::*;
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
    // This profile can replay legacy rows only. Never infer placement
    // without the native EC2 subnet and group ownership checks.
    require(lb.vpc_id.is_empty() && ids.is_empty() && lb.subnet_zones.is_empty())
}
pub(crate) fn create_load_balancer(
    tx: &Transaction<'_>,
    _host: &dyn Host,
    lb: LoadBalancer,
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
    auth(OP, "*")?;
    Err(err(
        "UnsupportedOperation",
        "New placement requires EC2 subnet and security group validation.",
    ))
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
