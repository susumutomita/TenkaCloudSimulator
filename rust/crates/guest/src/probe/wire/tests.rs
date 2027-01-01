#![allow(
    clippy::disallowed_methods,
    reason = "synthetic paired timestamps for shared wire fixtures"
)]
use super::*;
use crate::probe::{
    operation::{Observation, Snapshot as Op},
    scope::{ScopedSnapshot, fixture},
};
use std::time::{Duration, Instant, SystemTime};

fn sample() -> ScopedSnapshot {
    let scope = fixture();
    let at = |millis| SystemTime::UNIX_EPOCH + Duration::from_millis(1_700_000_000_000 + millis);
    let anchor = Instant::now();
    let t = |n| Time {
        epoch: at(n),
        monotonic: anchor + Duration::from_millis(n),
    };
    let route = TcpRoute {
        local_ip: [192, 0, 2, 1].into(),
        peer_ip: [192, 0, 2, 2].into(),
        local_mac: [2, 0, 0, 0, 0, 1],
        peer_mac: [2, 0, 0, 0, 0, 2],
        local_port: 40000,
        peer_port: 80,
        any_peer_port: false,
    };
    ScopedSnapshot {
        binding: scope.binding(),
        service: scope.service("web").unwrap().clone(),
        operation: Op {
            key: 1u128.to_be_bytes(),
            port: 80,
            path: "/".into(),
            started_at: t(0),
            deadline: t(1000),
            deadline_epoch_only: false,
            route: Some(route),
            result: Some(Ok(Observation {
                route,
                path: "/".into(),
                status: 200,
                started_at: t(1),
                received_at: t(20),
            })),
            settled: true,
        },
    }
}

#[test]
fn go_wire_golden() {
    let cases: serde_json::Value = serde_json::from_str(include_str!(
        "../../../../../../test/fixtures/probe-operation-wire-v1.json"
    ))
    .unwrap();
    for case in cases.as_array().unwrap() {
        let mut v = sample();
        let op = &mut v.operation;
        let name = case["name"].as_str().unwrap();
        match name {
            "unknown" | "success" => (),
            "pending" | "allocated" => {
                op.settled = false;
                op.result = None;
                if name == "pending" {
                    op.route = None;
                }
            }
            "ready-unsettled" => op.settled = false,
            "probe_failed" => op.result = Some(Err(Error::Closed)),
            "canceled" => op.result = Some(Err(Error::Cancelled)),
            "deadline_exceeded" => op.result = Some(Err(Error::Deadline)),
            "expired-no-route" => {
                op.route = None;
                op.deadline.epoch = op.started_at.epoch - Duration::from_millis(1);
                op.deadline.monotonic = op.started_at.monotonic - Duration::from_millis(1);
                op.result = Some(Err(Error::Deadline));
            }
            _ => panic!("unknown golden case {name}"),
        }
        let actual = if name == "unknown" {
            fixture().wire_snapshot(op.key).unwrap()
        } else {
            Some(snapshot(v).unwrap())
        };
        assert_eq!(
            serde_json::to_value(actual).unwrap(),
            case["snapshot"],
            "{name}"
        );
    }
}
fn obs(op: &mut Op) -> &mut Observation {
    op.result.as_mut().unwrap().as_mut().unwrap()
}
#[test]
fn rejects_inconsistent_snapshots() {
    let changes: &[fn(&mut ScopedSnapshot)] = &[
        |v| v.binding.owner = [0; 32],
        |v| v.operation.key = [0; 16],
        |v| v.service.port = 8080,
        |v| {
            v.service.path = "/else".into();
            v.operation.path = v.service.path.clone();
        },
        |v| v.operation.result = None,
        |v| v.operation.route = None,
        |v| v.operation.route.as_mut().unwrap().any_peer_port = true,
        |v| v.operation.route.as_mut().unwrap().local_port = 0,
        |v| v.operation.route.as_mut().unwrap().peer_mac = [0; 6],
        |v| obs(&mut v.operation).route.local_port += 1,
        |v| obs(&mut v.operation).received_at = v.operation.deadline,
        |v| {
            let t = v.operation.deadline;
            let received = &mut obs(&mut v.operation).received_at;
            *received = t;
            received.monotonic += Duration::from_nanos(1);
        },
        |v| v.operation.started_at.epoch = SystemTime::UNIX_EPOCH,
        |v| {
            v.operation.started_at.epoch = SystemTime::UNIX_EPOCH
                + Duration::from_millis(MAX_WIRE_MILLIS as u64)
                + Duration::from_nanos(1)
        },
        |v| {
            let o = obs(&mut v.operation);
            o.received_at.monotonic = o.started_at.monotonic - Duration::from_nanos(1);
        },
        |v| obs(&mut v.operation).status = 600,
        |v| obs(&mut v.operation).status = 99,
        |v| v.operation.deadline.epoch += OBSERVATION_TIMEOUT,
    ];
    for (i, change) in changes.iter().enumerate() {
        let mut v = sample();
        change(&mut v);
        assert!(matches!(snapshot(v), Err(Error::Config)), "case {i}");
    }
}

#[test]
fn combined_failures_keep_go_wire_priority() {
    for (first, second, expected) in [
        (Error::Io, Error::DrainUncertain, "probe_failed"),
        (Error::Cancelled, Error::DrainPending, "canceled"),
        (Error::Io, Error::Cancelled, "canceled"),
        (Error::Cancelled, Error::Deadline, "deadline_exceeded"),
        (Error::Deadline, Error::Cancelled, "deadline_exceeded"),
    ] {
        let mut v = sample();
        let e = crate::probe::after_cleanup::<(), ()>(Err(first), Err(second)).unwrap_err();
        assert_eq!(e.to_string(), format!("{first}\n{second}"));
        v.operation.result = Some(Err(e));
        let output = snapshot(v).unwrap().result.unwrap();
        assert_eq!(output.error, expected);
        assert!(output.observation.is_none());
    }
}
