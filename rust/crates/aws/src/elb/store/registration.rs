//! Target registration is metadata only. Invocations and health probes run
//! separately and must recheck the target policy at the time of execution.
use super::*;
fn eligible(tx: &Transaction<'_>, region: &str, tg: &TargetGroup, target: &str) -> Result<()> {
    let lb = load_balancer(tx, region, target)?
        .filter(|v| v.vpc_id == tg.vpc_id)
        .ok_or_else(|| {
            err(
                "InvalidTarget",
                "The Application Load Balancer does not exist in the VPC of the target group.",
            )
        })?;
    if listener(tx, &lb.arn, tg.port)?.is_none() {
        return Err(err(
            "InvalidTarget",
            format!(
                "The Application Load Balancer needs a listener on port {}, the port of the target group.",
                tg.port
            ),
        ));
    }
    if tx.query_row(
        "SELECT count(*) FROM aws_elb_targets WHERE function_arn=?",
        [target],
        |r| r.get::<_, i64>(0),
    )? >= 2
    {
        return Err(err(
            "TooManyRegistrationsForTargetId",
            "An Application Load Balancer can be registered with at most 2 target groups.",
        ));
    }
    Ok(())
}
#[cfg(all(not(target_family = "wasm"), feature = "python"))]
fn lambda(tx: &Transaction<'_>, region: &str, group: &str, target: &str) -> Result<()> {
    let name = function_name(region, target)?;
    let (policy, _) = crate::lambda::policy::read(tx, region, name).map_err(|e| {
        if e.0 == "ResourceNotFoundException" {
            err(
                "InvalidTarget",
                "The specified Lambda function does not exist.",
            )
        } else {
            internal()
        }
    })?;
    if !crate::lambda::policy::allows_elb(&policy, region, name, group) {
        return Err(denied(format!(
            "elasticloadbalancing principal does not have permission to invoke {target} from target group {group}"
        )));
    }
    Ok(())
}
#[cfg(not(all(not(target_family = "wasm"), feature = "python")))]
fn lambda(_: &Transaction<'_>, _: &str, _: &str, _: &str) -> Result<()> {
    Err(err(
        "InvalidTarget",
        "The specified Lambda function does not exist.",
    ))
}
pub(in crate::elb) struct Change<'a> {
    pub operation: &'a str,
    pub region: &'a str,
    pub group: &'a str,
    pub target: &'a str,
    pub port: i64,
}
pub(in crate::elb) fn change(
    tx: &Transaction<'_>,
    host: &dyn Host,
    q: Change<'_>,
    auth: &mut Authorize<'_>,
) -> Result<()> {
    let Change {
        operation,
        region,
        group,
        target,
        port,
    } = q;
    let register = operation == "RegisterTargets";
    if instance_target(target).is_some() {
        arn(region, group, "target group")?;
        auth(&format!("elasticloadbalancing:{operation}"), group)?;
        return Err(err(
            "UnsupportedOperation",
            "Instance targets require EC2 placement validation.",
        ));
    }
    arn(region, group, "target group")?;
    let alb = arn_region(target, "Application Load Balancer").is_some();
    if alb {
        arn(region, target, "Application Load Balancer")?;
    } else {
        function_name(region, target)?;
    }
    auth(&format!("elasticloadbalancing:{operation}"), group)?;
    let (tg, epoch) = target_group_for(tx, region, group)?;
    if alb && (tg.kind != "alb" || port != 0 && port != tg.port) {
        return Err(err(
            "InvalidTarget",
            "An Application Load Balancer is a target only of a target group of type alb, on the port of that group.",
        ));
    }
    if !register {
        if tx.execute(
            "DELETE FROM aws_elb_targets WHERE target_group=? AND function_arn=?",
            [group, target],
        )? > 0
        {
            bump(tx, host, group)?;
        }
        return Ok(());
    }
    if !alb && !tg.kind.is_empty() {
        return Err(err(
            "InvalidTarget",
            "A Lambda function is a target only of a target group of type lambda.",
        ));
    }
    if let Some(old) = tx
        .query_row(
            "SELECT function_arn FROM aws_elb_targets WHERE target_group=?",
            [group],
            |r| r.get::<_, String>(0),
        )
        .optional()?
    {
        if old == target {
            return Ok(());
        }
        return Err(err(
            "TooManyTargets",
            if alb {
                "A target group of type alb can have only one registered Application Load Balancer."
            } else {
                "A Lambda target group can have only one registered function."
            },
        ));
    }
    if alb {
        eligible(tx, region, &tg, target)?;
    } else {
        lambda(tx, region, group, target)?;
    }
    tx.execute("INSERT INTO aws_elb_targets(target_group,function_arn,epoch,state,reason,description,successes,failures,due) VALUES(?,?,?,'initial','Elb.InitialHealthChecking','Initial health checking in progress.',0,0,0)",params![group,target,epoch])?;
    bump(tx, host, group)
}
#[derive(Clone)]
pub(in crate::elb) struct TargetHealth {
    pub target: String,
    pub port: i64,
    pub state: String,
    pub reason: String,
    pub description: String,
}
pub(in crate::elb) fn health(
    tx: &Transaction<'_>,
    region: &str,
    key: &str,
    targets: &[String],
) -> Result<Vec<TargetHealth>> {
    arn(region, key, "target group")?;
    for t in targets {
        if arn_region(t, "Application Load Balancer") != Some(region)
            && instance_target(t).is_none()
        {
            function_name(region, t)?;
        }
    }
    let (tg, _) = target_group_for(tx, region, key)?;
    let mut saved=tx.query_row("SELECT function_arn,state,reason,description FROM aws_elb_targets WHERE target_group=?",[key],|r|Ok(TargetHealth{target:r.get(0)?,state:r.get(1)?,reason:r.get(2)?,description:r.get(3)?,port:tg.port})).optional()?;
    let function = saved.as_ref().map(|v| v.target.clone());
    if let Some(v) = &mut saved {
        if let Some((id, port)) = instance_target(&v.target) {
            v.target = id.into();
            v.port = port;
        }
        if tg.load_balancer_arns.is_empty() {
            v.state = "unused".into();
            v.reason = "Target.NotInUse".into();
            v.description =
                "Target group is not configured to receive traffic from the load balancer".into();
        } else if !tg.health.enabled {
            v.state = "unavailable".into();
            v.reason = "Target.HealthCheckDisabled".into();
            v.description = "Health checks are disabled".into();
        }
    }
    if targets.is_empty() {
        return Ok(saved.into_iter().collect());
    }
    let mut out = Vec::new();
    for target in targets {
        if let Some(v) = &saved
            && function.as_ref() == Some(&target_key(target, tg.port))
        {
            out.push(v.clone());
            continue;
        }
        let (id, port) = instance_target(target).unwrap_or((target, 0));
        out.push(TargetHealth {
            target: id.into(),
            port: if port != 0 { port } else { tg.port },
            state: "unused".into(),
            reason: "Target.NotRegistered".into(),
            description: "Target is not registered to the target group".into(),
        });
    }
    Ok(out)
}
