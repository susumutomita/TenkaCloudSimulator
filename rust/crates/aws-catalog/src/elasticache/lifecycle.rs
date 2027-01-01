//! Clock-based ElastiCache transitions. Only an operation may persist
//! changes. A view evaluates the status into a response document.
mod endpoint;
#[cfg(test)]
mod tests;
pub use endpoint::{Endpoint, port_id, targets, version};

use crate::{
    authorize::internal,
    dispatch::Fields,
    raw::{Fault, Raw},
    references,
    store::{Row, read},
    value::{Failure, scalar::date::iso},
};
use rusqlite::Connection;
use time::{Duration, OffsetDateTime};

pub const TRANSITION: &str = "SimulatorTransition";
pub const SINCE: &str = "SimulatorTransitionSince";
pub const NODE_QUOTA: i64 = 300;
pub const GROUP_LIMIT: i64 = 50;
pub const SNAPSHOT_LIMIT: i64 = 100;
const STEP: Duration = Duration::milliseconds(3000);

pub fn busy(kind: &str) -> &'static str {
    match kind {
        "cacheCluster" => "InvalidCacheClusterStateFault",
        "replicationGroup" => "InvalidReplicationGroupStateFault",
        "snapshot" => "InvalidSnapshotStateFault",
        _ => "",
    }
}
pub fn missing(kind: &str) -> &'static str {
    match kind {
        "cacheCluster" => "CacheClusterNotFoundFault",
        "replicationGroup" => "ReplicationGroupNotFoundFault",
        _ => "",
    }
}
fn text<'a>(document: &'a Fields, key: &str) -> &'a str {
    match document.get(key) {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}

fn timestamp(document: &Fields, key: &str) -> Result<OffsetDateTime, Failure> {
    let s = text(document, key);
    // The wire decoder also supports compact offsets. A stored timestamp
    // must use RFC3339Nano, with a colon between zone hours and minutes.
    if !s.ends_with('Z')
        && !s
            .as_bytes()
            .last_chunk::<6>()
            .is_some_and(|zone| matches!(zone[0], b'+' | b'-') && zone[3] == b':')
    {
        return Err(internal());
    }
    iso(s).ok_or_else(internal)
}

pub fn state(kind: &str, document: &Fields, now: OffsetDateTime) -> Result<&'static str, Failure> {
    let created = match kind {
        "cacheCluster" => Some("CacheClusterCreateTime"),
        "replicationGroup" => Some("ReplicationGroupCreateTime"),
        _ => None,
    };
    if let Some(member) = created
        && now - timestamp(document, member)? < STEP
    {
        return Ok("creating");
    }
    if !document.contains_key(TRANSITION) {
        return if kind == "snapshot" {
            Err(internal())
        } else {
            Ok("available")
        };
    }
    let since = timestamp(document, SINCE)?;
    let transition = match text(document, TRANSITION) {
        "creating" => "creating",
        "modifying" => "modifying",
        "snapshotting" => "snapshotting",
        _ => return Err(internal()),
    };
    Ok(if now - since < STEP {
        transition
    } else {
        "available"
    })
}

pub fn view(
    kind: &str,
    row: &Row,
    document: &mut Fields,
    now: OffsetDateTime,
    deleting: bool,
    show_nodes: bool,
    endpoint: &dyn Fn(&str) -> Option<u16>,
) -> Result<(), Failure> {
    let member = match kind {
        "cacheCluster" => "CacheClusterStatus",
        "replicationGroup" => "Status",
        "snapshot" => "SnapshotStatus",
        _ => return Ok(()),
    };
    let status = if deleting {
        "deleting"
    } else {
        state(kind, document, now)?
    };
    document.insert(member.into(), Raw::String(status.into()));
    if !matches!(status, "creating" | "deleting") {
        endpoint::project(kind, row, document, show_nodes, endpoint);
    }
    Ok(())
}

fn fault(kind: &str, code: &str, message: String) -> Failure {
    Failure {
        fault: Fault {
            kind: kind.into(),
            message,
        },
        code: Some(code.into()),
        fields: Fields::new(),
    }
}

pub fn require_available(
    kind: &str,
    document: &Fields,
    now: OffsetDateTime,
) -> Result<(), Failure> {
    let status = state(kind, document, now)?;
    if status != "available" {
        return Err(fault(
            "conflict",
            busy(kind),
            format!("The resource is {status}; this operation requires available."),
        ));
    }
    Ok(())
}

pub fn nodes_of(document: &Fields) -> i64 {
    let Some(Raw::Number(n)) = document.get("NumCacheNodes") else {
        return 1;
    };
    n.parse::<f64>()
        .ok()
        .filter(|n| n.is_finite())
        .map_or(1, |n| n as i64)
}

pub fn node_budget(db: &Connection, row: &Row) -> references::Result<()> {
    let rows = read::list(db, &row.service, &row.region, "cacheCluster", "")?;
    let mut total = nodes_of(&row.document);
    for other in rows {
        if row.arn != other.arn {
            total = total.wrapping_add(nodes_of(&other.document));
        }
    }
    if total > NODE_QUOTA {
        return Err(fault("limit","NodeQuotaForCustomerExceededFault",format!("The Region would hold {total} cache nodes; the quota is {NODE_QUOTA} nodes per Region.")).into());
    }
    Ok(())
}

pub fn group_budget(db: &Connection, row: &Row) -> references::Result<()> {
    let rows = read::list(db, &row.service, &row.region, "replicationGroup", "")?;
    if rows.len() >= GROUP_LIMIT as usize {
        return Err(fault(
            "limit",
            "ClusterQuotaForCustomerExceededFault",
            format!("The simulator holds at most {GROUP_LIMIT} replication groups per Region."),
        )
        .into());
    }
    Ok(())
}

/// Validate against the state under the write lock. Existing over-quota
/// regions can still reduce their usage or update unrelated settings.
pub fn modifiable(db: &Connection, previous: &Row, next: &Row) -> references::Result<()> {
    let now = timestamp(&next.document, SINCE)?;
    require_available(&previous.kind, &previous.document, now)?;
    if previous.kind == "cacheCluster" && nodes_of(&next.document) > nodes_of(&previous.document) {
        node_budget(db, next)?;
    }
    Ok(())
}
pub fn snapshot_deletable(row: &Row, now: OffsetDateTime) -> references::Result<()> {
    Ok(require_available("snapshot", &row.document, now)?)
}
