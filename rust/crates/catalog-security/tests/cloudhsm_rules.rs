use rules::*;
use std::{collections::BTreeMap, time::Duration};
use tenka_sim_catalog_security::cloudhsm as rules;
#[test]
fn retention_and_scoped_filter_fields() {
    assert_eq!(retention(None), Err(Invalid::MissingPolicy));
    for days in ["6", "380", "7.5", ""] {
        assert_eq!(retention(Some(("DAYS", days))), Err(Invalid::Retention));
    }
    assert_eq!(retention(Some(("DAYS", "379"))), Ok(379));
    assert_eq!(
        cluster("hsm2m.medium", Some("FIPS"), None, Some(("DAYS", "7"))),
        Ok(())
    );
    assert_eq!(
        cluster("hsm2m.medium", Some("NON_FIPS"), Some("DUALSTACK"), None),
        Err(Invalid::DualStack)
    );
    assert_eq!(
        cluster("hsm2m.medium", None, None, None),
        Err(Invalid::Mode)
    );
    let input = BTreeMap::from([
        (
            "states".into(),
            vec!["Pending_deletion".into(), "ready".into()],
        ),
        ("neverExpires".into(), vec!["FALSE".into()]),
    ]);
    assert!(matches!(
        Filters::parse(Resource::Cluster, &input),
        Err(Invalid::Filter(_))
    ));
    let filters = Filters::parse(Resource::Backup, &input).unwrap();
    assert!(filters.matches(|key| match key {
        "BackupState" => Some("READY"),
        "NeverExpires" => Some("false"),
        _ => None,
    }));
    assert!(!filters.matches(|key| (key == "BackupState").then_some("READY")));
}
#[test]
fn retention_is_scoped_by_cluster_and_preserves_source() {
    let day = Duration::from_secs(86400);
    let at = day * 7;
    let entry = |id| Backup {
        id,
        cluster: "a",
        ready: true,
        copy: false,
        never_expires: false,
        created: Some(Duration::ZERO),
        delete_at: None,
    };
    let rows = [
        entry("expired"),
        Backup {
            never_expires: true,
            ..entry("kept")
        },
        entry("newest"),
        Backup {
            copy: true,
            ..entry("copy")
        },
        Backup {
            cluster: "b",
            ..entry("other")
        },
        Backup {
            ready: false,
            delete_at: Some(at),
            ..entry("pending")
        },
    ];
    let policies = BTreeMap::from([("a", 7), ("b", 7)]);
    assert!(age(at - Duration::from_nanos(1), &policies, &rows).is_empty());
    assert_eq!(
        age(at, &policies, &rows),
        [
            Change::Retire {
                id: "expired",
                delete_at: day * 14
            },
            Change::Purge("pending")
        ]
    );
}

#[test]
fn placement_keeps_first_subnet_in_each_zone() {
    let mut p = Placement::default();
    assert!(p.add("a", "v", "east"));
    assert!(!p.add("b", "v", "east"));
    assert!(!p.add("c", "w", "west"));
    assert!(p.add("d", "v", "west"));
    assert_eq!(p.zones["east"], "a");
}
