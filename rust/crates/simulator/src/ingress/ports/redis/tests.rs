use super::*;
use crate::{NativeHost, schema};
use std::cell::Cell;
use tenka_sim_aws_catalog::{raw::Raw, store::write};
const OPERATOR: &str = "0123456789abcdef0123456789abcdef";
fn fixture() -> (Simulator<NativeHost>, Endpoint) {
    let host = NativeHost::default();
    let db = schema::memory(&Default::default(), &host).unwrap();
    let row = Row {
        service: "elasticache".into(),
        region: "us-east-1".into(),
        kind: "replicationGroup".into(),
        name: "cache".into(),
        id: "cache".into(),
        seq: 123,
        generation: 1,
        arn: "arn:aws:elasticache:us-east-1:123456789012:replicationgroup:cache".into(),
        document: [
            ("TransitEncryptionEnabled".into(), Raw::Bool(true)),
            ("ClusterMode".into(), Raw::String("enabled".into())),
        ]
        .into(),
        ..Row::default()
    };
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(&tx, &row).unwrap();
    tx.commit().unwrap();
    let sim = Simulator::new(host, OPERATOR, db)
        .unwrap()
        .with_local_ports(Some(ports::Directory {
            authority: vec![].into(),
            endpoints: Default::default(),
        }));
    let (title, targets) = sim.redis_targets("elasticache");
    let mut endpoints = targets.unwrap();
    assert_eq!(title, TITLE);
    assert_eq!(endpoints.len(), 1);
    (sim, endpoints.pop().unwrap())
}
#[test]
fn discovers_group_default_and_authenticates_before_timing() {
    let (sim, endpoint) = fixture();
    assert_eq!(endpoint.mode, "redis 7.1.0 cluster=true");
    assert!(endpoint.view.secure);
    assert_eq!(endpoint.id, format!("{}#123", endpoint.owner.arn));
    assert_eq!(endpoint.view.id, endpoint.id);
    assert_eq!(endpoint.view.action, ACTION);
    let result = sim.redis_login(&endpoint, b"default", b"invalid", || (), || panic!());
    assert_eq!(result.err().unwrap(), wrong());
    let count = Cell::new(0);
    for name in [b"default".as_slice(), b"TCSIMOPERATOR"] {
        let (login, _) = sim
            .redis_login(
                &endpoint,
                name,
                OPERATOR.as_bytes(),
                || (),
                || count.set(count.get() + 1),
            )
            .unwrap();
        assert_eq!(login.name(), "default");
        assert!(!login.expired(std::time::Duration::MAX));
    }
    assert_eq!(count.get(), 2);
}
#[test]
fn replaced_owner_ends_command_before_starting_clock() {
    let (sim, endpoint) = fixture();
    let (login, _) = sim
        .redis_login(&endpoint, b"default", OPERATOR.as_bytes(), || (), || {})
        .unwrap();
    {
        let db = sim._state.lock().unwrap();
        let tx = db.unchecked_transaction().unwrap();
        write::delete_row(&tx, &endpoint.owner).unwrap();
        let replacement = Row {
            seq: 124,
            ..endpoint.owner.clone()
        };
        write::insert_row(&tx, &replacement).unwrap();
        tx.commit().unwrap();
    }
    let err = sim
        .redis_transaction(
            &endpoint,
            &login,
            0,
            &Watches::default(),
            || panic!(),
            || false,
            |_, _| panic!(),
        )
        .err()
        .unwrap();
    assert!(err.end);
    assert_eq!(
        err.message,
        "NOAUTH the resource of this endpoint no longer exists"
    );
}
#[test]
fn a_latched_limit_rolls_back_writes_and_keeps_the_session() {
    let (sim, endpoint) = fixture();
    let (login, _) = sim
        .redis_login(&endpoint, b"default", OPERATOR.as_bytes(), || (), || {})
        .unwrap();
    let watches = Watches::default();
    let begun = Cell::new(false);
    let value = data::Value {
        kind: "string".into(),
        text: b"value".to_vec(),
        ..Default::default()
    };
    let err = sim
        .redis_transaction(
            &endpoint,
            &login,
            1,
            &watches,
            || begun.set(true),
            || false,
            |tx, access| {
                assert!(begun.get() && access.on);
                assert_eq!(tx.owner, 123);
                assert_eq!(tx.db, 1);
                tx.put(b"k", &value).unwrap();
                assert!(tx.get(b"k").is_some());
                tx.fail(data::Error::Work);
                Reply::Null
            },
        )
        .err()
        .unwrap();
    assert!(!err.end);
    assert_eq!(err.message, data::Error::Work.reply());
    let second = sim.redis_transaction(
        &endpoint,
        &login,
        1,
        &watches,
        || {},
        || false,
        |tx, _| {
            assert!(tx.get(b"k").is_none());
            Reply::Integer(1)
        },
    );
    assert!(matches!(second, Ok(Reply::Integer(1))));
}

#[test]
fn iam_session_ends_only_after_twelve_hours() {
    let (sim, endpoint) = fixture();
    let (mut login, start) = sim
        .redis_login(&endpoint, b"default", OPERATOR.as_bytes(), || 42, || {})
        .unwrap();
    assert_eq!(start, 42);
    login.user.iam = true;
    let end = std::time::Duration::from_secs(12 * 60 * 60);
    assert!(!login.expired(end));
    assert!(login.expired(end + std::time::Duration::from_nanos(1)));
}
