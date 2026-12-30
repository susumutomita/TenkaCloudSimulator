//! Order authorization before reads. Keep row changes, dependent snapshots
//! and history on the transaction opened by the generic table handler.
use super::{clusters, control, events, instance, private_topology, snapshots};
use crate::{
    lookup::Lookup,
    raw::Raw,
    references::Result,
    store::{self, Row},
};
use rusqlite::Transaction;

pub fn authorize_create(q: &mut Lookup<'_, '_, '_, '_>, r: &Row) -> Result<()> {
    if matches!(
        q.call.name,
        "RestoreDBInstanceFromDBSnapshot"
            | "RestoreDBClusterFromSnapshot"
            | "RestoreDBClusterToPointInTime"
    ) && !r.tags.is_empty()
    {
        q.auth.action("rds:AddTagsToResource", &r.arn)?;
    } else if r.kind == "dbInstance"
        && (clusters::aurora(&r.document) || clusters::docdb(&r.document) == "neptune")
        && let Some(Raw::String(name)) = r.document.get("DBClusterIdentifier")
    {
        let target = instance::arn(q, "dbCluster", name);
        q.authorize_target(&target, None)?;
    }
    Ok(())
}
pub fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    r: &mut Row,
) -> Result<Option<Row>> {
    private_topology(q, tx, r)?;
    clusters::creating(tx, r, q.call.name, q.env.now, q.env.entropy)?;
    match q.call.name {
        "CreateDBSnapshot" | "CopyDBSnapshot" | "RestoreDBInstanceFromDBSnapshot" => {
            instance::record(q, tx, r)?
        }
        "CreateDBClusterSnapshot"
        | "CopyDBClusterSnapshot"
        | "RestoreDBClusterFromSnapshot"
        | "RestoreDBClusterToPointInTime" => return snapshots::record(q, tx, r),
        _ if q.call.spec["Record"].is_string() => {
            return Err(store::Error::Invalid("unbound RDS create record").into());
        }
        _ => (),
    }
    Ok(None)
}
pub fn update(q: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, r: &mut Row) -> Result<()> {
    if q.call.spec["Record"].is_string() {
        instance::record(q, tx, r)?;
    }
    events::record(tx, r, q.call.name, q.env.now)
}
pub fn delete(q: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, r: &mut Row) -> Result<()> {
    match q.call.name {
        "DeleteDBInstance" => {
            if clusters::tracked(&r.document) {
                clusters::instance_writable(tx, r, q.env.now, "deleted")?;
            }
            instance::record(q, tx, r)?;
        }
        "DeleteDBCluster" => control::generic_cluster(q, tx, r)?,
        "DeleteDBClusterSnapshot" => {
            control::snapshot_guard(r, q.env.now)?;
            snapshots::record(q, tx, r)?;
        }
        _ => (),
    }
    events::record(tx, r, q.call.name, q.env.now)
}
