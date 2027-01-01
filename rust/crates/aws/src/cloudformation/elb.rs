//! CloudFormation resources use the same ELBv2 readers and transactional
//! operations as the direct API. Ownership is committed with the stack.
use super::{
    Error, Result, internal,
    records::{Record, Resource},
    store::{authorize, conflict, namespace},
};
use crate::elb::{self, form, store};
use rusqlite::{Transaction, params};
use serde_json::Value;
use std::collections::BTreeMap;
use tenka_sim_core::{Host, policy::Snapshot};

mod declaration;
pub(super) use declaration::compile;
use declaration::{Declared, read};
#[cfg(test)]
mod tests;
const LB: &str = "AWS::ElasticLoadBalancingV2::LoadBalancer";
const GROUP: &str = "AWS::ElasticLoadBalancingV2::TargetGroup";
const LISTENER: &str = "AWS::ElasticLoadBalancingV2::Listener";

pub(super) fn kind(k: &str) -> bool {
    matches!(k, LB | GROUP | LISTENER)
}

impl From<elb::Error> for Error {
    fn from(e: elb::Error) -> Self {
        if e.code == "InternalFailure" {
            internal()
        } else {
            Self::validation(e.message)
        }
    }
}

pub(super) fn permissions(
    policy: &Snapshot,
    _record: &Record,
    r: &Resource,
    deleting: bool,
) -> Result<()> {
    let suffix = r
        .kind
        .strip_prefix("AWS::ElasticLoadBalancingV2::")
        .ok_or_else(internal)?;
    if deleting {
        return authorize(
            policy,
            &format!("elasticloadbalancing:Delete{suffix}"),
            &r.physical_id,
        );
    }
    let resource = if r.kind == LISTENER {
        r.properties["LoadBalancerArn"].as_str().unwrap_or_default()
    } else {
        &r.physical_id
    };
    authorize(
        policy,
        &format!("elasticloadbalancing:Create{suffix}"),
        resource,
    )?;
    for (key, action) in [
        ("Targets", "elasticloadbalancing:RegisterTargets"),
        ("Tags", "elasticloadbalancing:AddTags"),
    ] {
        if r.properties[key].as_array().is_some_and(|a| !a.is_empty()) {
            authorize(policy, action, &r.physical_id)?;
        }
    }
    Ok(())
}

pub(super) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    record: &Record,
    r: &Resource,
) -> Result<()> {
    let declared = read(record, &r.logical_id, &r.kind, &r.properties)?;
    tx.execute(
        "INSERT INTO aws_cfn_ownership(namespace,kind,physical_id,stack_id) VALUES(?,?,?,?)",
        params![namespace(record, r), r.kind, r.physical_id, record.id],
    )
    .map_err(|e| conflict(e, &format!("{} already belongs to a stack.", r.physical_id)))?;
    // The stack checks all resource permissions before entering this phase.
    let mut authorized = |_: &str, _: &str| Ok(());
    let arn = match declared {
        Declared::Balancer(lb) => store::create_load_balancer(tx, host, lb, &mut authorized)?.arn,
        Declared::Group(tg, target) => {
            let arn = store::create_target_group(tx, host, tg, &mut authorized)?.arn;
            if arn == r.physical_id
                && let Some(target) = target
            {
                elb::instance::register(tx, host, &record.region, &arn, &target, &mut authorized)?;
            }
            arn
        }
        Declared::Listener(l) => store::create_listener(tx, host, l, &mut authorized)?.arn,
    };
    if arn != r.physical_id {
        return Err(Error(
            "AlreadyExistsException",
            "A load balancing resource with the same name or port exists outside this stack."
                .into(),
        ));
    }
    Ok(())
}

/// Check undeclared consumers before stopping any instance in the stack.
pub(super) fn free(tx: &Transaction<'_>, record: &Record, r: &Resource) -> Result<()> {
    let sql = match r.kind.as_str() {
        GROUP => "SELECT load_balancer FROM aws_elb_listeners WHERE target_group=?",
        LB => {
            "SELECT target_group FROM aws_elb_targets WHERE function_arn=?1
 UNION ALL SELECT owner FROM aws_ec2_endpoint_refs WHERE balancer=?1
 UNION ALL SELECT id FROM aws_cloudfront_vpc_origins WHERE alb=?1"
        }
        _ => return Ok(()),
    };
    let mut stmt = tx.prepare(sql)?;
    for row in stmt.query_map([&r.physical_id], |row| row.get::<_, String>(0))? {
        let user = row?;
        if !record.resources.iter().any(|own| own.physical_id == user) {
            return Err(Error::validation(format!(
                "{} is in use by {user}, and this stack does not declare that use. Delete or detach that first.",
                r.physical_id
            )));
        }
    }
    Ok(())
}

pub(super) fn remove(
    tx: &Transaction<'_>,
    host: &dyn Host,
    record: &Record,
    r: &Resource,
) -> Result<()> {
    let mut authorized = |_: &str, _: &str| Ok(());
    let arn = &r.physical_id;
    match r.kind.as_str() {
        LB => {
            tx.execute(
                "DELETE FROM aws_elb_targets WHERE function_arn=? AND target_group IN
 (SELECT physical_id FROM aws_cfn_ownership WHERE stack_id=? AND kind=?)",
                params![arn, record.id, GROUP],
            )?;
            store::delete_load_balancer(tx, host, &record.region, arn, &mut authorized)?;
        }
        GROUP => {
            tx.execute(
                "DELETE FROM aws_elb_listeners WHERE target_group=? AND load_balancer IN
 (SELECT physical_id FROM aws_cfn_ownership WHERE stack_id=? AND kind=?)",
                params![arn, record.id, LB],
            )?;
            store::delete_target_group(tx, host, &record.region, arn, &mut authorized)?;
        }
        LISTENER => {
            if let Err(e) = store::delete_listener(tx, host, &record.region, arn, &mut authorized)
                && e.code != "ListenerNotFound"
            {
                return Err(e.into());
            }
        }
        _ => return Err(internal()),
    }
    Ok(())
}

pub(super) fn removed(tx: &Transaction<'_>, _record: &Record, r: &Resource) -> Result<()> {
    let sql = match r.kind.as_str() {
        LB => "SELECT count(*) FROM aws_elb_load_balancers WHERE arn=?",
        GROUP => "SELECT count(*) FROM aws_elb_target_groups WHERE arn=?",
        LISTENER => "SELECT count(*) FROM aws_elb_listeners WHERE arn=?",
        _ => return Err(internal()),
    };
    let count: i64 = tx.query_row(sql, [&r.physical_id], |row| row.get(0))?;
    if count != 0 {
        return Err(internal());
    }
    Ok(())
}
