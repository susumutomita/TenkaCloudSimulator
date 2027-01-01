//! Instance registrations refer to a stack-owned instance and its subnet.
//! Target selection and the generation change share the API transaction.
use super::{
    Authorize, Host, OptionalExtension, Result, TargetGroup, Transaction, arn, err,
    instance_target, internal, store, target_key,
};
use crate::{cfn::records::Record, ec2};

pub(super) fn placement(
    tx: &Transaction<'_>,
    region: &str,
    instance: &str,
) -> Result<Option<ec2::store::Network>> {
    const KIND: &str = "AWS::EC2::Instance";
    let data: Option<String> = tx
        .query_row(
            "SELECT s.document FROM aws_cfn_ownership o JOIN aws_cfn_stacks s ON s.id=o.stack_id
         WHERE o.namespace=? AND o.kind=? AND o.physical_id=?",
            [format!("ec2-instance:{region}").as_str(), KIND, instance],
            |r| r.get(0),
        )
        .optional()?;
    let Some(data) = data else { return Ok(None) };
    let stack: Record = serde_json::from_str(&data).map_err(|_| internal())?;
    let Some(member) = stack
        .resources
        .iter()
        .find(|r| r.kind == KIND && r.physical_id == instance)
    else {
        return Ok(None);
    };
    let subnet = member.properties["SubnetId"].as_str().unwrap_or_default();
    ec2::store::read(tx, region, subnet).map_err(|_| internal())
}

fn group(
    tx: &Transaction<'_>,
    region: &str,
    id: &str,
    target: &str,
    action: &str,
    authorize: &mut Authorize<'_>,
) -> Result<(TargetGroup, i64, String)> {
    arn(region, id, "target group")?;
    authorize(action, id)?;
    let (group, epoch) = store::target_group_for(tx, region, id)?;
    if group.kind != "instance" {
        return Err(err(
            "InvalidTarget",
            "An instance is a target only of a target group of type instance.",
        ));
    }
    let key = target_key(target, group.port);
    Ok((group, epoch, key))
}

pub(crate) fn register(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    id: &str,
    target: &str,
    authorize: &mut Authorize<'_>,
) -> Result<()> {
    let (group, epoch, key) = group(
        tx,
        region,
        id,
        target,
        "elasticloadbalancing:RegisterTargets",
        authorize,
    )?;
    let current: Option<String> = tx
        .query_row(
            "SELECT function_arn FROM aws_elb_targets WHERE target_group=?",
            [id],
            |r| r.get(0),
        )
        .optional()?;
    if let Some(saved) = current {
        if saved == key {
            return Ok(());
        }
        return Err(err(
            "TooManyTargets",
            "A target group can have only one registered target in the simulator.",
        ));
    }
    let (instance, _) = instance_target(&key).unwrap_or_default();
    if placement(tx, region, instance)?.is_none_or(|s| s.vpc_id != group.vpc_id) {
        return Err(err(
            "InvalidTarget",
            format!("The instance '{instance}' does not exist in the VPC of the target group."),
        ));
    }
    tx.execute("INSERT INTO aws_elb_targets(target_group,function_arn,epoch,state,reason,description,successes,failures,due) VALUES(?,?,?,'initial','Elb.InitialHealthChecking','Initial health checking in progress.',0,0,0)",rusqlite::params![id,key,epoch])?;
    store::bump(tx, host, id)
}
pub(crate) fn deregister(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    id: &str,
    target: &str,
    authorize: &mut Authorize<'_>,
) -> Result<()> {
    let (_, _, key) = group(
        tx,
        region,
        id,
        target,
        "elasticloadbalancing:DeregisterTargets",
        authorize,
    )?;
    if tx.execute(
        "DELETE FROM aws_elb_targets WHERE target_group=? AND function_arn=?",
        [id, key.as_str()],
    )? != 0
    {
        store::bump(tx, host, id)?;
    }
    Ok(())
}
