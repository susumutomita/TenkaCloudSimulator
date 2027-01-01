use super::*;
use crate::{
    raw::json_object,
    store::{testing::db, write},
};

const START: OffsetDateTime = OffsetDateTime::UNIX_EPOCH;
fn string(s: &str) -> Raw {
    Raw::String(s.into())
}
fn row(kind: &str, seq: i64) -> Row {
    let mut r = Row {
        service: "elasticache".into(),
        region: "east".into(),
        kind: kind.into(),
        id: seq.to_string(),
        name: seq.to_string(),
        arn: format!("arn:{kind}:{seq}"),
        seq,
        ..Row::default()
    };
    let created = match kind {
        "cacheCluster" => "CacheClusterCreateTime",
        "replicationGroup" => "ReplicationGroupCreateTime",
        "snapshot" => {
            r.document.insert(TRANSITION.into(), string("creating"));
            SINCE
        }
        _ => return r,
    };
    r.document
        .insert(created.into(), string("1970-01-01T00:00:00Z"));
    r
}

#[test]
fn three_second_boundary_is_exact_for_all_transition_types() {
    let tick = Duration::nanoseconds(1);
    for kind in ["cacheCluster", "replicationGroup", "snapshot"] {
        let mut doc = row(kind, 1).document;
        assert_eq!(state(kind, &doc, START - tick).unwrap(), "creating");
        assert_eq!(state(kind, &doc, START + STEP - tick).unwrap(), "creating");
        assert_eq!(state(kind, &doc, START + STEP).unwrap(), "available");
        let failure = require_available(kind, &doc, START).unwrap_err();
        assert_eq!(failure.code.as_deref(), Some(busy(kind)));
        assert_eq!(failure.fault.kind, "conflict");
        assert_eq!(
            failure.fault.message,
            "The resource is creating; this operation requires available."
        );
        for action in ["modifying", "snapshotting"] {
            doc.insert(TRANSITION.into(), string(action));
            doc.insert(SINCE.into(), string("1970-01-01T01:00:03.000000001+01:00"));
            assert_eq!(state(kind, &doc, START + STEP + STEP).unwrap(), action);
            assert_eq!(
                state(kind, &doc, START + STEP + STEP + tick).unwrap(),
                "available"
            );
        }
    }
}

#[test]
fn stored_status_cannot_override_time_or_hide_damage() {
    let mut doc = row("cacheCluster", 1).document;
    doc.insert("CacheClusterStatus".into(), string("creating"));
    assert_eq!(
        state("cacheCluster", &doc, START + STEP).unwrap(),
        "available"
    );
    doc.insert(TRANSITION.into(), string("rebooting"));
    doc.insert(SINCE.into(), string("1970-01-01T00:00:00Z"));
    assert_eq!(state("cacheCluster", &doc, START).unwrap(), "creating");
    assert_eq!(
        state("cacheCluster", &doc, START + STEP)
            .unwrap_err()
            .fault
            .kind,
        "internal"
    );
    doc.insert(TRANSITION.into(), string("modifying"));
    for bad in [
        Raw::Number("7".into()),
        string("1970-01-01T00:00:00+0000"),
        string("yesterday"),
        Raw::Null,
    ] {
        doc.insert(SINCE.into(), bad);
        assert!(state("cacheCluster", &doc, START + STEP).is_err());
    }
    assert!(state("cacheCluster", &Fields::new(), START).is_err());
    assert!(state("snapshot", &Fields::new(), START).is_err());
    let snap = row("snapshot", 1);
    assert!(snapshot_deletable(&snap, START).is_err());
    snapshot_deletable(&snap, START + STEP).unwrap();
}

#[test]
fn cluster_projection_needs_node_info_and_a_live_endpoint() {
    let cluster = row("cacheCluster", 25);
    let open = |id: &str| {
        assert_eq!(id, "arn:cacheCluster:25#25");
        Some(12345)
    };
    for (now, deleting, show, live, status, shown) in [
        (START, false, true, true, "creating", false),
        (START + STEP, true, true, true, "deleting", false),
        (START + STEP, false, false, true, "available", false),
        (START + STEP, false, true, false, "available", false),
        (START + STEP, false, true, true, "available", true),
    ] {
        let mut doc = cluster.document.clone();
        view(
            &cluster.kind,
            &cluster,
            &mut doc,
            now,
            deleting,
            show,
            &|id| if live { open(id) } else { None },
        )
        .unwrap();
        assert_eq!(doc["CacheClusterStatus"], string(status));
        assert_eq!(doc.contains_key("CacheNodes"), shown);
        if shown {
            let expected=json_object(br#"{"CacheNodeId":"0001","CacheNodeStatus":"available","CacheNodeCreateTime":"1970-01-01T00:00:00Z","Endpoint":{"Address":"127.0.0.1","Port":12345}}"#).unwrap();
            assert_eq!(doc["CacheNodes"], Raw::Array(vec![Raw::Object(expected)]));
        }
    }
    assert!(!cluster.document.contains_key("CacheNodes"));
    let mut doc = Fields::new();
    view(
        "serverlessCache",
        &cluster,
        &mut doc,
        START,
        false,
        true,
        &|_| panic!(),
    )
    .unwrap();
    assert!(doc.is_empty());
    view(
        "snapshot",
        &cluster,
        &mut doc,
        START,
        true,
        true,
        &|_| panic!(),
    )
    .unwrap();
    assert_eq!(doc["SnapshotStatus"], string("deleting"));
}

#[test]
fn group_projection_distinguishes_primary_and_configuration_even_while_modifying() {
    let address = Raw::Object(json_object(br#"{"Address":"127.0.0.1","Port":6412}"#).unwrap());
    for cluster in [false, true] {
        let mut group = row("replicationGroup", 1);
        if cluster {
            group
                .document
                .insert("ClusterMode".into(), string("enabled"));
        }
        group
            .document
            .insert(TRANSITION.into(), string("modifying"));
        group
            .document
            .insert(SINCE.into(), string("1970-01-01T00:00:03Z"));
        let mut doc = group.document.clone();
        view(
            &group.kind,
            &group,
            &mut doc,
            START + STEP,
            false,
            false,
            &|_| Some(6412),
        )
        .unwrap();
        assert_eq!(doc["Status"], string("modifying"));
        let Raw::Array(groups) = &doc["NodeGroups"] else {
            panic!()
        };
        let [Raw::Object(first)] = groups.as_slice() else {
            panic!()
        };
        assert_eq!(first["NodeGroupId"], string("0001"));
        assert_eq!(first["Status"], string("available"));
        if cluster {
            assert_eq!(first["Slots"], string("0-16383"));
            assert_eq!(doc["ConfigurationEndpoint"], address);
            assert!(!first.contains_key("PrimaryEndpoint"));
        } else {
            assert_eq!(first["PrimaryEndpoint"], address);
            assert!(!doc.contains_key("ConfigurationEndpoint"));
        }
    }
}

#[test]
fn only_redis_and_valkey_targets_are_bound_in_kind_then_creation_order() {
    let db = db();
    let tx = db.unchecked_transaction().unwrap();
    for (kind, seq, engine) in [
        ("replicationGroup", 1, ""),
        ("cacheCluster", 2, "memcached"),
        ("cacheCluster", 3, ""),
        ("cacheCluster", 5, "valkey"),
        ("cacheCluster", 4, "redis"),
        ("serverlessCache", 6, "valkey"),
    ] {
        let mut r = row(kind, seq);
        if !engine.is_empty() {
            r.document.insert("Engine".into(), string(engine));
        }
        if seq == 5 {
            r.document.insert("EngineVersion".into(), string("6.x"));
            r.document
                .insert("TransitEncryptionEnabled".into(), Raw::Bool(true));
            r.document.insert("ClusterMode".into(), string("enabled"));
        }
        write::insert_row(&tx, &r).unwrap();
    }
    let open = targets(&tx).unwrap();
    assert_eq!(
        open.iter().map(|v| v.row.seq).collect::<Vec<_>>(),
        [4, 5, 1]
    );
    assert_eq!(open[2].engine, "redis");
    assert_eq!(open[2].version, "7.1.0");
    assert!(!open[2].secure && !open[2].cluster);
    assert!(open[1].secure && open[1].cluster);
    assert_eq!(open[1].version, "6.2.0");
    assert_eq!(version("7"), "7.0.0");
    assert_eq!(version("6.1.2.3"), "6.1.2.3");
}

fn nodes(row: &mut Row, count: i64) {
    row.document
        .insert("NumCacheNodes".into(), Raw::Number(count.to_string()));
}

#[test]
fn node_budget_counts_only_other_clusters_in_region_and_allows_shrink() {
    let db = db();
    let tx = db.unchecked_transaction().unwrap();
    let mut previous = row("cacheCluster", 1);
    nodes(&mut previous, 299);
    let mut other = row("cacheCluster", 2);
    other.region = "west".into();
    write::insert_row(&tx, &previous).unwrap();
    write::insert_row(&tx, &other).unwrap();
    let mut next = previous.clone();
    nodes(&mut next, 300);
    next.document
        .insert(SINCE.into(), string("1970-01-01T00:00:02.999999999Z"));
    let Err(references::Error::Modeled(f)) = modifiable(&tx, &previous, &next) else {
        panic!()
    };
    assert_eq!(f.code.as_deref(), Some("InvalidCacheClusterStateFault"));
    next.document
        .insert(SINCE.into(), string("1970-01-01T00:00:03Z"));
    modifiable(&tx, &previous, &next).unwrap();
    let one = row("cacheCluster", 3);
    node_budget(&tx, &one).unwrap();
    write::insert_row(&tx, &one).unwrap();
    let Err(references::Error::Modeled(f)) = modifiable(&tx, &previous, &next) else {
        panic!()
    };
    assert_eq!(f.code.as_deref(), Some("NodeQuotaForCustomerExceededFault"));
    assert_eq!(
        f.fault.message,
        "The Region would hold 301 cache nodes; the quota is 300 nodes per Region."
    );
    let mut old = row("cacheCluster", 4);
    nodes(&mut old, 50);
    write::insert_row(&tx, &old).unwrap();
    nodes(&mut next, 298);
    assert!(node_budget(&tx, &next).is_err());
    modifiable(&tx, &previous, &next).unwrap();
}

#[test]
fn group_budget_is_regional_and_exclusive_at_fifty() {
    let db = db();
    let tx = db.unchecked_transaction().unwrap();
    for seq in 1..=50 {
        let group = row("replicationGroup", seq);
        if seq == 50 {
            group_budget(&tx, &group).unwrap();
        }
        write::insert_row(&tx, &group).unwrap();
    }
    let mut next = row("replicationGroup", 51);
    let Err(references::Error::Modeled(f)) = group_budget(&tx, &next) else {
        panic!()
    };
    assert_eq!(
        f.code.as_deref(),
        Some("ClusterQuotaForCustomerExceededFault")
    );
    next.region = "west".into();
    group_budget(&tx, &next).unwrap();
}
