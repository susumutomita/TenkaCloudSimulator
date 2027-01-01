//! Regional WAF ACLs and their stack-owned associations. Association ownership
//! is tied to an incarnation by SQLite cascades and reassignment triggers.
mod compile;
pub(super) use compile::compile;
#[cfg(test)]
mod tests;

use super::{
    Error, Result, internal,
    records::{Record, Resource},
    store::authorize,
};
use crate::waf::{self, store};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::Value;
use std::collections::BTreeMap;
use tenka_sim_core::{Host, policy::Snapshot};

pub(super) const ACL: &str = "AWS::WAFv2::WebACL";
pub(super) const ASSOCIATION: &str = "AWS::WAFv2::WebACLAssociation";
const BALANCER: &str = "AWS::ElasticLoadBalancingV2::LoadBalancer";

pub(super) fn kind(k: &str) -> bool {
    matches!(k, ACL | ASSOCIATION)
}
fn field<'a>(p: &'a Value, key: &str) -> &'a str {
    p[key].as_str().unwrap_or_default()
}
fn native(e: waf::Error) -> Error {
    if e.0 == "WAFInternalErrorException" {
        internal()
    } else {
        Error(e.0, e.1)
    }
}
fn validation(e: waf::Error) -> Error {
    if e.0 == "WAFInternalErrorException" {
        internal()
    } else {
        Error::validation(e.1)
    }
}
fn bindings(balancer: bool) -> &'static str {
    if balancer {
        "aws_cfn_waf_balancer_bindings"
    } else {
        "aws_cfn_waf_bindings"
    }
}

pub(super) fn permissions(
    policy: &Snapshot,
    record: &Record,
    r: &Resource,
    deleting: bool,
) -> Result<()> {
    if r.kind == ASSOCIATION {
        let (action, change) = if deleting {
            ("wafv2:DisassociateWebACL", "Delete")
        } else {
            ("wafv2:AssociateWebACL", "Create")
        };
        let target = store::resource_of(&record.region, &r.physical_id).map_err(native)?;
        let mut permission = Ok(());
        if !target.permits(change, &mut |action: &str, resource: &str| {
            permission = authorize(policy, action, resource);
            permission.is_ok()
        }) {
            return permission;
        }
        return authorize(policy, action, field(&r.properties, "WebACLArn"));
    }
    if deleting {
        authorize(policy, "wafv2:GetWebACL", &r.physical_id)?;
        authorize(policy, "wafv2:DeleteWebACL", &r.physical_id)
    } else {
        authorize(policy, "wafv2:CreateWebACL", "*")
    }
}

pub(super) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    record: &mut Record,
    index: usize,
) -> Result<()> {
    let region = &record.region;
    let r = record.resources.get_mut(index).ok_or_else(internal)?;
    let arn = &r.physical_id;
    tx.execute(
        "INSERT INTO aws_cfn_ownership(namespace,kind,physical_id,stack_id) VALUES(?,?,?,?)",
        params![format!("wafv2:{region}"), r.kind, arn, record.id],
    )?;
    if r.kind == ACL {
        let (id, name) = store::acl_parts(region, arn).map_err(native)?;
        let acl = compile::acl(region, name, &r.properties)?;
        let summary = store::create(tx, host, region, acl, Some(id)).map_err(validation)?;
        r.state_parts = BTreeMap::from([("LockToken".into(), summary.lock_token)]);
        return Ok(());
    }
    let target = store::resource_of(region, arn).map_err(native)?;
    if store::protecting(tx, region, arn)
        .map_err(native)?
        .is_some()
    {
        return Err(Error(
            "AlreadyExistsException",
            "The resource already has a Web ACL association.".into(),
        ));
    }
    store::associate(tx, region, arn, field(&r.properties, "WebACLArn")).map_err(validation)?;
    let table = bindings(target.balancer());
    tx.execute(
        &format!("INSERT INTO {table}(region,resource_arn,stack_id) VALUES(?,?,?)"),
        params![region, arn, record.id],
    )?;
    Ok(())
}

fn binding(tx: &Transaction<'_>, record: &Record, r: &Resource) -> Result<bool> {
    let region = &record.region;
    let arn = &r.physical_id;
    let target = store::resource_of(region, arn).map_err(native)?;
    let Some((acl, _)) = store::protecting(tx, region, arn).map_err(native)? else {
        return Ok(false);
    };
    let table = bindings(target.balancer());
    let owned: bool = tx.query_row(
        &format!(
            "SELECT EXISTS(SELECT 1 FROM {table} WHERE region=? AND resource_arn=? AND stack_id=?)"
        ),
        params![region, arn, record.id],
        |row| row.get(0),
    )?;
    if !owned || acl.arn != field(&r.properties, "WebACLArn") {
        return Err(Error::validation(
            "The Web ACL association changed ownership.",
        ));
    }
    Ok(true)
}

// Check external references before a deletion can schedule custom callbacks.
pub(super) fn free(tx: &Transaction<'_>, record: &Record) -> Result<()> {
    for r in &record.resources {
        if super::elb::kind(&r.kind) {
            super::elb::free(tx, record, r)?;
        }
        if r.kind == ASSOCIATION {
            binding(tx, record, r)?;
        }
        if r.kind != ACL {
            continue;
        }
        let (id, _) = store::acl_parts(&record.region, &r.physical_id).map_err(native)?;
        let mut query=tx.prepare("SELECT resource_arn FROM aws_wafv2_balancer_associations WHERE acl_id=?1 UNION ALL SELECT resource_arn FROM aws_wafv2_associations WHERE acl_id=?1")?;
        let users = query.query_map([id], |row| row.get::<_, String>(0))?;
        for user in users {
            let user = user?;
            if !record.resources.iter().any(|own| own.physical_id == user) {
                return Err(Error::validation(format!(
                    "{} is in use by {user}, and this stack does not declare that use. Delete or detach that first.",
                    r.physical_id
                )));
            }
        }
    }
    Ok(())
}

pub(super) fn remove(tx: &Transaction<'_>, record: &Record, r: &Resource) -> Result<()> {
    let region = &record.region;
    if r.kind == ASSOCIATION {
        if binding(tx, record, r)? {
            store::disassociate(tx, region, &r.physical_id).map_err(native)?;
        }
        return Ok(());
    }
    let (id, name) = store::acl_parts(region, &r.physical_id).map_err(native)?;
    tx.execute("DELETE FROM aws_wafv2_balancer_associations WHERE region=? AND acl_id=? AND resource_arn IN (SELECT physical_id FROM aws_cfn_ownership WHERE stack_id=? AND kind=?)",params![region,id,record.id,BALANCER])?;
    // A replacement uses a different ID. A rule update on the same ACL
    // changes its lock token, which must be read in the deletion transaction.
    match store::get(tx, region, id, name)
        .and_then(|(_, token)| store::delete(tx, region, id, name, &token))
    {
        Err(e) if e.0 == "WAFNonexistentItemException" => Ok(()),
        result => result.map_err(validation),
    }
}

pub(super) fn check(tx: &Transaction<'_>, record: &Record, deleted: bool) -> Result<()> {
    for r in &record.resources {
        let present = match r.kind.as_str() {
            ACL => {
                let (id, name) =
                    store::acl_parts(&record.region, &r.physical_id).map_err(native)?;
                let token: Option<String> = tx
                    .query_row(
                        "SELECT lock_token FROM aws_wafv2_acls WHERE region=? AND id=? AND name=?",
                        params![record.region, id, name],
                        |row| row.get(0),
                    )
                    .optional()?;
                if !deleted
                    && token
                        .as_ref()
                        .is_some_and(|s| s.is_empty() || Some(s) != r.state_parts.get("LockToken"))
                {
                    return Err(internal());
                }
                token.is_some()
            }
            ASSOCIATION => binding(tx, record, r)?,
            _ => continue,
        };
        if present == deleted {
            return Err(internal());
        }
    }
    Ok(())
}
