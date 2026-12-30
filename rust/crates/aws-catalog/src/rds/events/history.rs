use super::*;

const TRANSITION: i64 = 3000;
const WEEK: i64 = 7 * 24 * 60 * 60 * 1000;

fn insert(
    tx: &Transaction<'_>,
    r: &Row,
    now: OffsetDateTime,
    after: i64,
    category: &str,
    message: &str,
) -> Result<()> {
    let source = match r.kind.as_str() {
        "dbInstance" => "db-instance",
        "dbCluster" => "db-cluster",
        "dbSnapshot" => "db-snapshot",
        "dbClusterSnapshot" => "db-cluster-snapshot",
        "dbParameterGroup" => "db-parameter-group",
        _ => "",
    };
    let at = millis(now);
    tx.execute("INSERT INTO aws_rds_events(region,at_ms,arn,source_type,source,category,message) VALUES(?,?,?,?,?,?,?)",
        params![r.region,at+after,r.arn,source,r.name,category,message]).map_err(store::Error::from)?;
    tx.execute("DELETE FROM aws_rds_events WHERE region=?1 AND (at_ms<?2 OR seq IN
        (SELECT seq FROM aws_rds_events WHERE region=?1 ORDER BY at_ms DESC,seq DESC LIMIT -1 OFFSET 1000))",
        params![r.region,at-WINDOW]).map_err(store::Error::from)?;
    Ok(())
}

/// Stack instances announce creation only when the engine reports readiness.
pub(in crate::rds) fn instance_created(
    tx: &Transaction<'_>,
    r: &Row,
    now: OffsetDateTime,
) -> Result<()> {
    insert(tx, r, now, 0, "creation", "DB instance created.")
}

pub fn restored(
    tx: &Transaction<'_>,
    r: &Row,
    offset_ms: i64,
    value: &str,
    now: OffsetDateTime,
) -> Result<()> {
    insert(
        tx,
        r,
        now,
        offset_ms,
        "restoration",
        &format!("Restored from snapshot {value}."),
    )
}

pub(in crate::rds) fn parameter(
    tx: &Transaction<'_>,
    r: &Row,
    now: OffsetDateTime,
    name: &str,
    value: &str,
    method: &str,
) -> Result<()> {
    insert(
        tx,
        r,
        now,
        0,
        "configuration change",
        &format!("Updated parameter {name} to {value} with apply method {method}."),
    )
}

pub fn record(tx: &Transaction<'_>, r: &Row, operation: &str, now: OffsetDateTime) -> Result<()> {
    if r.service != "rds" {
        return Ok(());
    }
    let tracked = r.document.contains_key("SimulatorAuroraSince")
        || r.document.contains_key("SimulatorDocDBState");
    let events: &[(i64, &str, &str)] = match operation {
        "CreateDBInstance"
        | "CreateDBCluster"
        | "RestoreDBClusterFromSnapshot"
        | "RestoreDBClusterToPointInTime"
        | "DeleteDBCluster"
            if !tracked =>
        {
            &[]
        }
        "CreateDBInstance" => &[(TRANSITION, "creation", "DB instance created.")],
        "RebootDBInstance" => &[
            (0, "availability", "DB instance shutdown."),
            (TRANSITION, "availability", "DB instance restarted."),
        ],
        "StopDBInstance" => &[
            (0, "notification", "DB instance stopped."),
            (
                WEEK,
                "notification",
                "DB instance is being started due to it exceeding the maximum allowed time being stopped.",
            ),
        ],
        "StartDBInstance" => &[],
        "DeleteDBInstance" => &[(0, "deletion", "DB instance deleted.")],
        "CreateDBSnapshot" => &[
            (0, "creation", "Creating manual snapshot."),
            (TRANSITION, "creation", "Manual snapshot created."),
        ],
        "DeleteDBSnapshot" => &[(0, "deletion", "Deleted user snapshot.")],
        "CreateDBCluster" | "RestoreDBClusterFromSnapshot" | "RestoreDBClusterToPointInTime" => {
            &[(TRANSITION, "creation", "DB cluster created.")]
        }
        "StopDBCluster" => &[
            (TRANSITION, "notification", "DB cluster stopped."),
            (
                TRANSITION + WEEK,
                "notification",
                "DB cluster is being started due to it exceeding the maximum allowed time being stopped.",
            ),
            (2 * TRANSITION + WEEK, "notification", "DB cluster started."),
        ],
        "StartDBCluster" => &[(TRANSITION, "notification", "DB cluster started.")],
        "DeleteDBCluster" => &[(0, "deletion", "DB cluster deleted.")],
        "CreateDBClusterSnapshot" => &[
            (0, "backup", "Creating manual cluster snapshot."),
            (TRANSITION, "backup", "Manual cluster snapshot created."),
        ],
        _ => return Ok(()),
    };
    tx.execute(
        "DELETE FROM aws_rds_events WHERE region=? AND arn=? AND at_ms>?",
        params![r.region, r.arn, millis(now)],
    )
    .map_err(store::Error::from)?;
    for &(after, category, message) in events {
        insert(tx, r, now, after, category, message)?;
    }
    Ok(())
}
