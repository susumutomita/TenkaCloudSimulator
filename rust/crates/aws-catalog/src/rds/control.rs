//! Transactional RDS cluster lifecycle and cluster snapshot deletion.
//! Authorization precedes the first cluster lookup. A final snapshot needs
//! both the delete action and create-snapshot permissions before any write.
use super::{clusters, events, instance::arn, snapshots};
use crate::{
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{Fault, Raw},
    references::Result,
    store::{Row, write},
    value::Failure,
};
use rusqlite::Transaction;
use serde_json::Value;
use time::OffsetDateTime;
#[cfg(all(test, any(feature = "all-services", feature = "service-rds")))]
mod tests;

const FINAL: &str = "FinalDBSnapshotIdentifier";

fn name(input: &Fields) -> &str {
    match input.get("DBClusterIdentifier") {
        Some(Raw::String(value)) => value,
        _ => "",
    }
}

pub fn start_stop(q: &mut Lookup<'_, '_, '_, '_>, out: &mut Projection<'_, '_>) -> Result<Fields> {
    let cluster_name: String = name(q.input)
        .chars()
        .map(|c| c.to_lowercase().next().unwrap_or(c))
        .collect();
    let resource = arn(q, "dbCluster", &cluster_name);
    q.auth.authorize(&resource)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let (want, next) = match q.call.name {
        "StartDBCluster" => ("stopped", "starting"),
        "StopDBCluster" => ("available", "stopping"),
        _ => return Err(crate::authorize::internal().into()),
    };
    let now = q.env.now;
    let mut row = clusters::available(&tx, &q.call.region, &cluster_name, want, now)?;
    if next == "stopping" {
        let mut ready = false;
        for member in clusters::members(&tx, &row, false)? {
            // A damaged member must fail the operation even if an earlier
            // member was already available.
            ready |= clusters::instance_status(&tx, &member, now)? == "available";
        }
        if !ready {
            return Err(clusters::fail(
                "conflict",
                "InvalidDBInstanceStateFault",
                "The cluster must have one or more instances in the available state to be stopped.",
            ));
        }
    }
    clusters::mark(&mut row.document, next, now);
    events::record(&tx, &row, q.call.name, now)?;
    write::update_row(&tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(out.output(&row)?)
}

pub fn delete_cluster(
    q: &mut Lookup<'_, '_, '_, '_>,
    res: &Value,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = name(q.input);
    let resource = arn(q, "dbCluster", id);
    q.auth.authorize(&resource)?;
    let found = clusters::cluster(q.db, &q.call.region, id)?;
    if let Some(Raw::String(final_id)) = q.input.get(FINAL) {
        let target = arn(q, "dbClusterSnapshot", final_id);
        q.auth.authorize(&target)?;
        for item in [&resource, &target] {
            q.auth.action("rds:CreateDBClusterSnapshot", item)?;
        }
    }
    let Some(found) = found.filter(|r| clusters::tracked(&r.document)) else {
        return crate::remove::run(q, res, out);
    };

    let tx = mutation::begin(q.call.request, q.db)?;
    let now = q.env.now;
    let mut row = clusters::available(&tx, &q.call.region, id, "available", now)?;
    // A concurrent recreation under the same name was never selected.
    if row.seq != found.seq {
        return Err(clusters::missing(id));
    }
    write::rds_unprotected(&row)?;
    let count = clusters::members(&tx, &row, false)?.len();
    if count != 0 {
        return Err(clusters::conflict(format!(
            "The cluster {id} still has {count} instances; delete them first."
        )));
    }
    snapshots::final_snapshot(q, &tx, &row)?;
    events::record(&tx, &row, q.call.name, now)?;
    write::delete_row(&tx, &row)?;
    mutation::commit(q.call.request, tx)?;
    row.document
        .insert("Status".into(), Raw::String("deleting".into()));
    Ok(out.output(&row)?)
}

/// Generic CheckInUse hook. The outer delete records the event and removes
/// the cluster with its generation guard in this same transaction.
pub fn generic_cluster(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &Row,
) -> Result<()> {
    write::rds_unprotected(row)?;
    if !clusters::aurora_tracked(&row.document) {
        if q.input.contains_key(FINAL) {
            return Err(Failure::from(Fault::invalid("The simulator takes a final snapshot only of an Aurora, docdb or neptune cluster created by this release: omit FinalDBSnapshotIdentifier and set SkipFinalSnapshot to true.")).into());
        }
        return Ok(());
    }
    // Validate the stored transition even for SkipFinalSnapshot. Availability
    // is required by snapshot creation, not by a deletion without a snapshot.
    clusters::aurora_status(&row.document, q.env.now)?;
    if !clusters::members(tx, row, true)?.is_empty() {
        return Err(clusters::conflict(
            "Cluster cannot be deleted, it still contains DB instances in non-deleting state.",
        ));
    }
    snapshots::final_snapshot(q, tx, row)?;
    snapshots::drop_data(tx, row.seq)
}

pub fn snapshot_guard(row: &Row, now: OffsetDateTime) -> Result<()> {
    let aurora = clusters::aurora_tracked(&row.document);
    let status = if aurora {
        clusters::aurora_status(&row.document, now)?
    } else {
        clusters::status(&row.document, now)?
    };
    if status == "available" {
        return Ok(());
    }
    let id = &row.name;
    let message = if aurora {
        format!("The DB cluster snapshot {id} is {status}; it can be deleted only while available.")
    } else {
        format!("The cluster snapshot {id} is {status}; only an available snapshot can be deleted.")
    };
    Err(clusters::fail(
        "conflict",
        "InvalidDBClusterSnapshotStateFault",
        message,
    ))
}
