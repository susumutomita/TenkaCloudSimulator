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
/// Do not validate the replacement of a row selected before this transaction.
/// The generation-checked DELETE remains the authority on stale requests.
pub fn in_use(q: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, r: &Row) -> Result<()> {
    let mut current = match store::read::find_arn(tx, "rds", &r.arn) {
        Ok(row) if row.seq == r.seq && row.generation == r.generation => row,
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => return Ok(()),
        Err(e) => return Err(e.into()),
    };
    instance::advance(&mut current, q.env.now);
    match q.call.name {
        "DeleteDBInstance" if clusters::tracked(&current.document) => {
            clusters::instance_writable(tx, &current, q.env.now, "deleted")
        }
        "DeleteDBCluster" => control::generic_cluster(q, tx, &current),
        "DeleteDBClusterSnapshot" => control::snapshot_guard(&current, q.env.now),
        _ => Ok(()),
    }
}
pub fn delete(q: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, r: &mut Row) -> Result<()> {
    match q.call.name {
        "DeleteDBInstance" => instance::record(q, tx, r)?,
        "DeleteDBClusterSnapshot" => {
            snapshots::record(q, tx, r)?;
        }
        _ => (),
    }
    events::record(tx, r, q.call.name, q.env.now)
}
