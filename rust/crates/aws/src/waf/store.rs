//! WAFv2 state shared by native operations and CloudFormation. Mutations
//! participate in the caller's transaction, including rate resets and grants.
mod resources;
#[cfg(test)]
mod tests;
pub(crate) use resources::*;

use super::{Error, Result, decode, internal, invalid, rate};
use crate::parameters::{audit, wire::encode};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::Serialize;
use tenka_sim_core::Host;
use tenka_sim_rules::waf::{self, Tag, WebAcl};

pub(crate) fn new_id(host: &dyn Host) -> Result<String> {
    audit::uuid(host).map_err(|_| internal())
}
fn validate(acl: &mut WebAcl, region: &str) -> Result<()> {
    acl.validate(region)
        .map_err(|(code, message)| Error(code, message.into()))
}

pub(crate) fn get(db: &Connection, region: &str, id: &str, name: &str) -> Result<(WebAcl, String)> {
    let (data, token): (String, String) = db
        .query_row(
            "SELECT document,lock_token FROM aws_wafv2_acls WHERE region=? AND id=? AND name=?",
            [region, id, name],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?
        .ok_or_else(|| {
            Error(
                "WAFNonexistentItemException",
                "Web ACL does not exist in this region.".into(),
            )
        })?;
    let mut acl: WebAcl = decode(data.as_bytes()).map_err(|_| internal())?;
    if acl.id != id
        || acl.name != name
        || acl.arn != waf::arn(region, name, id)
        || !waf::uuid(&token)
    {
        return Err(internal());
    }
    validate(&mut acl, region).map_err(|_| internal())?;
    Ok((acl, token))
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "PascalCase")]
pub(crate) struct Summary {
    pub name: String,
    pub id: String,
    #[serde(rename = "ARN")]
    pub arn: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
    pub lock_token: String,
}
fn summary(acl: WebAcl, lock_token: String) -> Summary {
    Summary {
        name: acl.name,
        id: acl.id,
        arn: acl.arn,
        description: acl.description,
        lock_token,
    }
}

pub(crate) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    mut acl: WebAcl,
    id: Option<&str>,
) -> Result<Summary> {
    let id = match id {
        None => new_id(host)?,
        Some(id) if waf::uuid(id) => id.to_owned(),
        _ => {
            return Err(invalid(
                "Provisioning requires a valid preallocated Web ACL UUID.",
            ));
        }
    };
    validate(&mut acl, region)?;
    if tx.query_row(
        "SELECT count(*) FROM aws_wafv2_acls WHERE region=? AND (name=? OR id=?)",
        [region, &acl.name, &id],
        |r| r.get::<_, i64>(0),
    )? != 0
    {
        return Err(Error(
            "WAFDuplicateItemException",
            "A Web ACL with this name or Id already exists.".into(),
        ));
    }
    if tx.query_row("SELECT count(*) FROM aws_wafv2_acls", [], |r| {
        r.get::<_, i64>(0)
    })? >= 100
    {
        return Err(Error(
            "WAFLimitsExceededException",
            "At most 100 Web ACLs are supported per process.".into(),
        ));
    }
    let token = new_id(host)?;
    acl.id = id;
    acl.arn = waf::arn(region, &acl.name, &acl.id);
    tx.execute(
        "INSERT INTO aws_wafv2_acls(region,id,name,document,lock_token) VALUES(?,?,?,?,?)",
        params![region, acl.id, acl.name, encode(&acl), token],
    )?;
    for tag in &acl.tags {
        tx.execute(
            "INSERT INTO aws_wafv2_tags(region,acl_id,key,value) VALUES(?,?,?,?)",
            [region, &acl.id, &tag.key, &tag.value],
        )?;
    }
    Ok(summary(acl, token))
}

pub(crate) fn update(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    mut acl: WebAcl,
    token: &str,
) -> Result<String> {
    if !acl.tags.is_empty() {
        return Err(invalid(
            "Tags are immutable in this simulator; UpdateWebACL does not accept Tags.",
        ));
    }
    validate(&mut acl, region)?;
    let (old, lock) = get(tx, region, &acl.id, &acl.name)?;
    if token != lock {
        return Err(Error(
            "WAFOptimisticLockException",
            "Retrieve the current LockToken before modifying this Web ACL.".into(),
        ));
    }
    rate::reset(tx, region, &old, &acl)?;
    acl.arn = old.arn;
    let next = new_id(host)?;
    let changed = tx.execute(
        "UPDATE aws_wafv2_acls SET document=?,lock_token=?
        WHERE region=? AND id=? AND lock_token=?",
        params![encode(&acl), next, region, acl.id, token],
    )?;
    if changed != 1 {
        return Err(Error(
            "WAFOptimisticLockException",
            "Web ACL changed concurrently.".into(),
        ));
    }
    Ok(next)
}

pub(crate) fn delete(
    tx: &Transaction<'_>,
    region: &str,
    id: &str,
    name: &str,
    token: &str,
) -> Result<()> {
    let (_, lock) = get(tx, region, id, name)?;
    if token != lock {
        return Err(Error(
            "WAFOptimisticLockException",
            "Retrieve the current LockToken before deleting this Web ACL.".into(),
        ));
    }
    if tx.query_row(
        &format!("SELECT count(*) FROM {ASSOCIATIONS} WHERE region=? AND acl_id=?"),
        [region, id],
        |r| r.get::<_, i64>(0),
    )? != 0
    {
        return Err(Error(
            "WAFAssociatedItemException",
            "Disassociate the Web ACL before deleting it.".into(),
        ));
    }
    tx.execute(
        "DELETE FROM aws_wafv2_acls WHERE region=? AND id=? AND lock_token=?",
        [region, id, token],
    )?;
    Ok(())
}

pub(crate) fn list(
    db: &Connection,
    region: &str,
    marker: &str,
    limit: i64,
) -> Result<Vec<Summary>> {
    let mut query = db.prepare(
        "SELECT document,lock_token FROM aws_wafv2_acls
        WHERE region=? AND id>? ORDER BY id LIMIT ?",
    )?;
    let mut rows = query.query(params![region, marker, limit])?;
    let mut out = Vec::new();
    while let Some(row) = rows.next()? {
        let data: String = row.get(0)?;
        let token: String = row.get(1)?;
        let mut acl: WebAcl = decode(data.as_bytes()).map_err(|_| internal())?;
        validate(&mut acl, region)?;
        if acl.arn != waf::arn(region, &acl.name, &acl.id) || !waf::uuid(&token) {
            return Err(internal());
        }
        out.push(summary(acl, token));
    }
    Ok(out)
}

pub(crate) fn tags(db: &Connection, region: &str, arn: &str) -> Result<Vec<Tag>> {
    let (id, name) = acl_parts(region, arn)?;
    get(db, region, id, name)?;
    let mut query = db
        .prepare("SELECT key,value FROM aws_wafv2_tags WHERE region=? AND acl_id=? ORDER BY key")?;
    let rows = query.query_map([region, id], |r| {
        Ok(Tag {
            key: r.get(0)?,
            value: r.get(1)?,
        })
    })?;
    Ok(rows.collect::<rusqlite::Result<_>>()?)
}
