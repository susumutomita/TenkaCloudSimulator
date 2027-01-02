//! Store helpers are also called by CloudFormation inside its stack transaction.
use super::*;
use serde::de::DeserializeOwned;
mod list;
mod placement;
mod registration;
pub(super) use list::{balancers, groups, listeners};
pub(crate) use placement::{create_load_balancer, delete_load_balancer};
pub(super) use registration::{Change, TargetHealth, change, health};
fn decode<T: DeserializeOwned>(doc: &str) -> Result<T> {
    serde_json::from_str(doc).map_err(|_| internal())
}
fn doc<T: DeserializeOwned>(
    tx: &Transaction<'_>,
    sql: &str,
    args: impl rusqlite::Params,
) -> Result<Option<T>> {
    tx.query_row(sql, args, |r| r.get::<_, String>(0))
        .optional()?
        .map(|s| decode(&s))
        .transpose()
}
fn strings(tx: &Transaction<'_>, sql: &str, args: impl rusqlite::Params) -> Result<Vec<String>> {
    Ok(tx
        .prepare(sql)?
        .query_map(args, |r| r.get(0))?
        .collect::<rusqlite::Result<_>>()?)
}
fn now(host: &dyn Host) -> Result<String> {
    let t = time::OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos())
        .map_err(|_| internal())?;
    t.format(time::macros::format_description!(
        "[year]-[month]-[day]T[hour]:[minute]:[second].[subsecond digits:3]Z"
    ))
    .map_err(|_| internal())
}
fn id(host: &dyn Host) -> Result<String> {
    tenka_sim_core::id::random_hex::<8>(host).map_err(|_| internal())
}
pub(super) fn no_lb() -> Error {
    err(
        "LoadBalancerNotFound",
        "One or more load balancers not found.",
    )
}
pub(super) fn no_tg() -> Error {
    err(
        "TargetGroupNotFound",
        "One or more target groups not found.",
    )
}
pub(super) fn no_listener() -> Error {
    err("ListenerNotFound", "One or more listeners not found.")
}
pub(crate) fn load_balancer(
    tx: &Transaction<'_>,
    region: &str,
    value: &str,
) -> Result<Option<LoadBalancer>> {
    doc(
        tx,
        "SELECT document FROM aws_elb_load_balancers WHERE arn=? AND region=?",
        [value, region],
    )
}
pub(crate) fn listener(tx: &Transaction<'_>, lb: &str, port: i64) -> Result<Option<Listener>> {
    doc(
        tx,
        "SELECT document FROM aws_elb_listeners WHERE load_balancer=? AND port=?",
        params![lb, port],
    )
}
fn read_listener(tx: &Transaction<'_>, region: &str, value: &str) -> Result<Listener> {
    doc(
        tx,
        "SELECT document FROM aws_elb_listeners WHERE arn=? AND region=?",
        [value, region],
    )?
    .ok_or_else(no_listener)
}
fn group(
    tx: &Transaction<'_>,
    region: &str,
    key: &str,
    by_name: bool,
) -> Result<Option<(TargetGroup, i64)>> {
    let sql = if by_name {
        "SELECT document,epoch FROM aws_elb_target_groups WHERE name=? AND region=?"
    } else {
        "SELECT document,epoch FROM aws_elb_target_groups WHERE arn=? AND region=?"
    };
    let Some((data, n)) = tx
        .query_row(sql, [key, region], |r| {
            Ok((r.get::<_, String>(0)?, r.get(1)?))
        })
        .optional()?
    else {
        return Ok(None);
    };
    let mut tg: TargetGroup = decode(&data)?;
    tg.load_balancer_arns = strings(
        tx,
        "SELECT DISTINCT load_balancer FROM aws_elb_listeners WHERE target_group=? ORDER BY load_balancer",
        [&tg.arn],
    )?;
    Ok(Some((tg, n)))
}
pub(crate) fn target_group_for(
    tx: &Transaction<'_>,
    region: &str,
    key: &str,
) -> Result<(TargetGroup, i64)> {
    group(tx, region, key, false)?.ok_or_else(no_tg)
}
fn linked(tx: &Transaction<'_>, lb: &str) -> Result<Vec<String>> {
    strings(
        tx,
        "SELECT DISTINCT target_group FROM aws_elb_listeners WHERE load_balancer=? AND target_group IS NOT NULL",
        [lb],
    )
}
fn used(tx: &Transaction<'_>, key: &str) -> Result<bool> {
    Ok(tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_elb_listeners WHERE target_group=?)",
        [key],
        |r| r.get(0),
    )?)
}
// Reset the observed health and discard results from older generations.
pub(crate) fn bump(tx: &Transaction<'_>, host: &dyn Host, key: &str) -> Result<()> {
    tx.execute(
        "UPDATE aws_elb_target_groups SET epoch=epoch+1 WHERE arn=?",
        [key],
    )?;
    tx.execute("UPDATE aws_elb_targets SET epoch=(SELECT epoch FROM aws_elb_target_groups WHERE arn=?),state='initial',reason='Elb.InitialHealthChecking',description='Initial health checking in progress.',successes=0,failures=0,due=? WHERE target_group=?",params![key,host.unix_millis().div_euclid(1000),key])?;
    Ok(())
}
fn add_tags(auth: &mut Authorize<'_>, key: &str, tags: &Tags) -> Result<()> {
    if !tags.is_empty() {
        auth("elasticloadbalancing:AddTags", key)?;
    }
    Ok(())
}
fn check(tg: &TargetGroup) -> Result<()> {
    if !tg.kind.is_empty() && !tg.health.enabled {
        return Err(config(
            "Health checks can be disabled only for a target group of type lambda.",
        ));
    }
    Ok(())
}
pub(crate) fn create_target_group(
    tx: &Transaction<'_>,
    host: &dyn Host,
    mut tg: TargetGroup,
    auth: &mut Authorize<'_>,
) -> Result<TargetGroup> {
    const OP: &str = "elasticloadbalancing:CreateTargetGroup";
    if let Some((old, _)) = group(tx, &tg.region, &tg.name, true)? {
        auth(OP, &old.arn)?;
        if old.health != tg.health
            || old.kind != tg.kind
            || old.port != tg.port
            || old.vpc_id != tg.vpc_id
        {
            return Err(err(
                "DuplicateTargetGroupName",
                format!(
                    "A target group with the same name '{}' exists, but with different settings.",
                    tg.name
                ),
            ));
        }
        return Ok(old);
    }
    if tg.id.is_empty() {
        tg.id = id(host)?;
    }
    tg.arn = target_group_arn(&tg.region, &tg.name, &tg.id);
    auth(OP, &tg.arn)?;
    add_tags(auth, &tg.arn, &tg.tags)?;
    if tx.query_row(
        "SELECT count(*) FROM aws_elb_target_groups WHERE region=?",
        [&tg.region],
        |r| r.get::<_, i64>(0),
    )? >= 100
    {
        return Err(err(
            "TooManyTargetGroups",
            "This local region supports at most 100 target groups.",
        ));
    }
    check(&tg)?;
    if !tg.kind.is_empty()
        && crate::ec2::store::read(tx, &tg.region, &tg.vpc_id)
            .map_err(|_| internal())?
            .is_none_or(|r| r.kind != "AWS::EC2::VPC")
    {
        return Err(invalid(
            "The VPC of the target group does not exist in this region.",
        ));
    }
    tg.created = now(host)?;
    tx.execute("INSERT INTO aws_elb_target_groups(arn,region,name,document,epoch,checks) VALUES(?,?,?,?,0,?)",params![tg.arn,tg.region,tg.name,encode(&tg),tg.health.enabled])?;
    Ok(tg)
}
pub(super) fn modify(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    key: &str,
    auth: &mut Authorize<'_>,
    form: &mut form::Form,
) -> Result<TargetGroup> {
    arn(region, key, "target group")?;
    auth("elasticloadbalancing:ModifyTargetGroup", key)?;
    let (mut tg, _) = target_group_for(tx, region, key)?;
    let next = form::health(form, tg.health.clone())?;
    form.finish()?;
    if next == tg.health {
        return Ok(tg);
    }
    tg.health = next;
    check(&tg)?;
    tx.execute(
        "UPDATE aws_elb_target_groups SET document=?,checks=? WHERE arn=?",
        params![encode(&tg), tg.health.enabled, key],
    )?;
    bump(tx, host, key)?;
    Ok(tg)
}
pub(crate) fn delete_target_group(
    tx: &Transaction<'_>,
    _host: &dyn Host,
    region: &str,
    key: &str,
    auth: &mut Authorize<'_>,
) -> Result<()> {
    arn(region, key, "target group")?;
    auth("elasticloadbalancing:DeleteTargetGroup", key)?;
    if group(tx, region, key, false)?.is_none() {
        return Ok(());
    }
    if used(tx, key)? {
        return Err(err(
            "ResourceInUse",
            format!("Target group '{key}' is currently in use by a listener or a rule."),
        ));
    }
    tx.execute("DELETE FROM aws_elb_target_groups WHERE arn=?", [key])?;
    Ok(())
}
fn fits(lb: &LoadBalancer, l: &Listener, tg: Option<&TargetGroup>) -> Result<()> {
    let network = lb.kind == "network";
    if network != (l.protocol == "TCP") {
        return Err(err(
            "UnsupportedProtocol",
            "Application Load Balancers have HTTP listeners and Network Load Balancers have TCP listeners in the simulator.",
        ));
    }
    if network && tg.is_none() {
        return Err(err(
            "InvalidLoadBalancerAction",
            "A Network Load Balancer listener can only forward to a target group.",
        ));
    }
    if let Some(tg) = tg {
        if network != (tg.kind == "alb") {
            return Err(config(
                "A Network Load Balancer forwards to a target group of type alb and an Application Load Balancer to one of type lambda or instance.",
            ));
        }
        if !tg.kind.is_empty() && tg.vpc_id != lb.vpc_id {
            return Err(config(
                "The target group and the load balancer must be in the same VPC.",
            ));
        }
    }
    Ok(())
}
pub(crate) fn create_listener(
    tx: &Transaction<'_>,
    host: &dyn Host,
    mut l: Listener,
    auth: &mut Authorize<'_>,
) -> Result<Listener> {
    arn(&l.region, &l.load_balancer_arn, "load balancer")?;
    let forward = l.action.kind == "forward";
    if forward {
        arn(&l.region, &l.action.target_group_arn, "target group")?;
    }
    auth("elasticloadbalancing:CreateListener", &l.load_balancer_arn)?;
    let lb = load_balancer(tx, &l.region, &l.load_balancer_arn)?.ok_or_else(no_lb)?;
    if let Some(old) = listener(tx, &lb.arn, l.port)? {
        if old.protocol == l.protocol && old.action == l.action {
            return Ok(old);
        }
        return Err(err(
            "DuplicateListener",
            "A listener already exists on this port.",
        ));
    }
    let tg = if forward {
        let (tg, _) = target_group_for(tx, &l.region, &l.action.target_group_arn)?;
        if tg.load_balancer_arns.iter().any(|other| other != &lb.arn) {
            return Err(err(
                "TargetGroupAssociationLimit",
                format!(
                    "The following target groups cannot be associated with more than one load balancer: {}",
                    tg.arn
                ),
            ));
        }
        Some(tg)
    } else {
        None
    };
    fits(&lb, &l, tg.as_ref())?;
    if tx.query_row(
        "SELECT count(*) FROM aws_elb_listeners WHERE load_balancer=?",
        [&lb.arn],
        |r| r.get::<_, i64>(0),
    )? >= 10
    {
        return Err(err(
            "TooManyListeners",
            "This local load balancer supports at most 10 listeners.",
        ));
    }
    if l.arn.is_empty() {
        l.arn = listener_arn(&lb.arn, &id(host)?);
    }
    add_tags(auth, &l.arn, &l.tags)?;
    tx.execute("INSERT INTO aws_elb_listeners(arn,region,load_balancer,port,target_group,document) VALUES(?,?,?,?,?,?)",params![l.arn,l.region,lb.arn,l.port,forward.then_some(&l.action.target_group_arn),encode(&l)])?;
    if tg.is_some_and(|v| v.load_balancer_arns.is_empty()) {
        bump(tx, host, &l.action.target_group_arn)?;
    }
    Ok(l)
}
pub(crate) fn delete_listener(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    key: &str,
    auth: &mut Authorize<'_>,
) -> Result<()> {
    arn(region, key, "listener")?;
    auth("elasticloadbalancing:DeleteListener", key)?;
    let l = read_listener(tx, region, key)?;
    tx.execute("DELETE FROM aws_elb_listeners WHERE arn=?", [key])?;
    if l.action.kind == "forward" && !used(tx, &l.action.target_group_arn)? {
        bump(tx, host, &l.action.target_group_arn)?;
    }
    Ok(())
}
