//! Evaluate stored lifecycle metadata without changing the record.
use super::{SINCE, TRANSITION, fault};
use crate::{
    authorize::internal,
    dispatch::Fields,
    raw::Raw,
    value::{Failure, scalar::date::iso},
};
use time::{Duration, OffsetDateTime};
pub(super) const STEP: Duration = Duration::milliseconds(3000);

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
pub(super) fn text<'a>(document: &'a Fields, key: &str) -> &'a str {
    match document.get(key) {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}

pub(super) fn timestamp(document: &Fields, key: &str) -> Result<OffsetDateTime, Failure> {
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

#[test]
fn transition_uses_the_stored_instant_even_after_a_restart() {
    let doc = Fields::from([
        (
            "CacheClusterCreateTime".into(),
            Raw::String("1970-01-01T00:00:00Z".into()),
        ),
        (TRANSITION.into(), Raw::String("modifying".into())),
        (
            SINCE.into(),
            Raw::String("1970-01-01T01:00:03.000000001+01:00".into()),
        ),
    ]);
    let now = OffsetDateTime::UNIX_EPOCH + Duration::seconds(6);
    assert_eq!(state("cacheCluster", &doc, now).unwrap(), "modifying");
    require_available("cacheCluster", &doc, now + Duration::nanoseconds(1)).unwrap();
}
