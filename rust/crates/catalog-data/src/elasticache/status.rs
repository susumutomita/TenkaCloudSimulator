//! Evaluate stored lifecycle metadata without changing the record.
use super::{Failure, Fault, Fields, Raw, fault, rules, text};
use tenka_sim_aws_catalog::{
    model::Model,
    value::{Canonical, decode},
};
const TRANSITION: &str = "SimulatorTransition";
const SINCE: &str = "SimulatorTransitionSince";
fn internal() -> Failure {
    Fault {
        kind: "internal".into(),
        message: "Simulator catalog state operation failed.".into(),
    }
    .into()
}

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
fn timestamp(model: &Model, document: &Fields, key: &str) -> Result<i128, Failure> {
    let raw = document.get(key).ok_or_else(internal)?;
    let s = text(Some(raw));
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
    match decode(model, "TStamp", raw, key, &Default::default()) {
        Ok(Canonical::Timestamp(t)) => Ok(t.unix_timestamp_nanos()),
        _ => Err(internal()),
    }
}

pub fn state(
    model: &Model,
    kind: &str,
    document: &Fields,
    now_ns: i128,
) -> Result<&'static str, Failure> {
    let created = match kind {
        "cacheCluster" => Some("CacheClusterCreateTime"),
        "replicationGroup" => Some("ReplicationGroupCreateTime"),
        _ => None,
    };
    if let Some(member) = created
        && rules::in_transition(now_ns, timestamp(model, document, member)?)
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
    let since = timestamp(model, document, SINCE)?;
    let transition = match text(document.get(TRANSITION)) {
        "creating" => "creating",
        "modifying" => "modifying",
        "snapshotting" => "snapshotting",
        _ => return Err(internal()),
    };
    Ok(if rules::in_transition(now_ns, since) {
        transition
    } else {
        "available"
    })
}

pub fn require_available(
    model: &Model,
    kind: &str,
    document: &Fields,
    now_ns: i128,
) -> Result<(), Failure> {
    let status = state(model, kind, document, now_ns)?;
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
    let service = tenka_sim_aws_catalog::load("elasticache").unwrap();
    let model = service.model();
    let now = 6_000_000_000;
    assert_eq!(
        state(model, "cacheCluster", &doc, now).unwrap(),
        "modifying"
    );
    require_available(model, "cacheCluster", &doc, now + 1).unwrap();
}
