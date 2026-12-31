use super::*;
pub(in crate::elb) fn balancers(
    tx: &Transaction<'_>,
    region: &str,
    arns: &[String],
    names: &[String],
) -> Result<Vec<LoadBalancer>> {
    let mut out = Vec::new();
    for a in arns {
        arn(region, a, "load balancer")?;
    }
    if names.is_empty() && arns.is_empty() {
        for raw in strings(
            tx,
            "SELECT document FROM aws_elb_load_balancers WHERE region=? ORDER BY name",
            [region],
        )? {
            out.push(decode(&raw)?);
        }
    } else {
        for a in arns {
            out.push(load_balancer(tx, region, a)?.ok_or_else(no_lb)?);
        }
        for n in names {
            out.push(
                doc(
                    tx,
                    "SELECT document FROM aws_elb_load_balancers WHERE region=? AND name=?",
                    [region, n],
                )?
                .ok_or_else(no_lb)?,
            );
        }
        out.sort_by(|a, b| a.name.cmp(&b.name));
        out.dedup_by(|a, b| a.arn == b.arn);
    }
    for lb in &out {
        placement::verify(tx, lb)?;
    }
    Ok(out)
}
fn exists(tx: &Transaction<'_>, region: &str, lb: &str) -> Result<()> {
    arn(region, lb, "load balancer")?;
    load_balancer(tx, region, lb)?.ok_or_else(no_lb)?;
    Ok(())
}
pub(in crate::elb) fn groups(
    tx: &Transaction<'_>,
    region: &str,
    lb: &str,
    arns: &[String],
    names: &[String],
) -> Result<Vec<TargetGroup>> {
    let mut out = Vec::new();
    let keys = if !lb.is_empty() {
        exists(tx, region, lb)?;
        linked(tx, lb)?
    } else if !arns.is_empty() {
        for a in arns {
            arn(region, a, "target group")?;
        }
        arns.to_vec()
    } else if !names.is_empty() {
        names.to_vec()
    } else {
        strings(
            tx,
            "SELECT arn FROM aws_elb_target_groups WHERE region=?",
            [region],
        )?
    };
    for key in keys {
        out.push(
            group(tx, region, &key, !names.is_empty())?
                .ok_or_else(no_tg)?
                .0,
        );
    }
    out.sort_by(|a, b| a.name.cmp(&b.name));
    out.dedup_by(|a, b| a.arn == b.arn);
    Ok(out)
}
pub(in crate::elb) fn listeners(
    tx: &Transaction<'_>,
    region: &str,
    lb: &str,
    arns: &[String],
) -> Result<Vec<Listener>> {
    let keys = if lb.is_empty() {
        arns.to_vec()
    } else {
        exists(tx, region, lb)?;
        strings(
            tx,
            "SELECT arn FROM aws_elb_listeners WHERE load_balancer=?",
            [lb],
        )?
    };
    let mut out = Vec::new();
    for key in keys {
        arn(region, &key, "listener")?;
        out.push(read_listener(tx, region, &key)?);
    }
    out.sort_by(|a, b| (&a.load_balancer_arn, a.port).cmp(&(&b.load_balancer_arn, b.port)));
    out.dedup_by(|a, b| a.arn == b.arn);
    Ok(out)
}
