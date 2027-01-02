use super::*;
use crate::probe::scope::fixture;
use serde_json::{Value, json};

#[test]
fn v1_golden_round_trip() {
    #[derive(Deserialize)]
    struct Case {
        name: String,
        json: String,
        valid: bool,
    }
    let cases: Vec<Case> = serde_json::from_str(include_str!(
        "../../../../../../test/fixtures/probe-command-wire-v1.json"
    ))
    .unwrap();
    assert!(!cases.is_empty());
    for c in cases {
        let result = decode(c.json.as_bytes());
        assert_eq!(result.is_ok(), c.valid, "{}", c.name);
        if let Ok(parsed) = result {
            assert_eq!(
                decode(&serde_json::to_vec(&parsed).unwrap()).unwrap(),
                parsed
            );
        }
    }
}

fn payload(scope: &Scope, version: i32, key: u8, deadline: Option<(&str, i64)>) -> Value {
    let mut command = json!({
        "version":version,
        "command": if deadline.is_some(){"start"}else{"read"},
        "binding":Binding::from(scope.binding()),
        "service":"web",
        "key":format!("{key:02x}").repeat(16),
    });
    if let Some((domain, ms)) = deadline {
        let field = if version == 1 { "epochMs" } else { "ticksMs" };
        command["deadline"] = json!({"domain":domain, (field):ms});
    }
    command
}
fn send(dispatcher: &Dispatcher<'_>, command: &Value) -> Result<Option<Snapshot>> {
    dispatcher.dispatch(&serde_json::to_vec(command).unwrap())
}

#[test]
fn exact_members_and_numeric_protocol_versions() {
    let s = fixture();
    let start = payload(&s, 2, 1, Some(("mono-ab", 12345))).to_string();
    let v2 = decode_v2(start.as_bytes()).unwrap();
    assert_eq!(decode_v2(&serde_json::to_vec(&v2).unwrap()).unwrap(), v2);
    assert!(decode(start.as_bytes()).is_err());
    for bad in [
        start.replace("\"version\":2", "\"version\":1"),
        start.replace("ticksMs", "epochMs"),
        start.replace("12345", "12345,\"ticksMs\":123"),
        start.replace("12345", "12345,\"epochMs\":null"),
        start.replace("12345", "1e999"),
        start.replace("12345", "1.5"),
        start.replace("12345", "-1"),
        start.replace("12345", "9007199254740992"),
        start.replace("12345", "null"),
        start.replace("12345", "\"12345\""),
        start.replace("mono-ab", &"b".repeat(65)),
    ] {
        assert_eq!(decode_v2(bad.as_bytes()), Err(Error::Config));
    }
    let decimal = start
        .replace("12345", "1.2345e4")
        .replace("\"version\":2", "\"version\":2.0");
    assert_eq!(decode_v2(decimal.as_bytes()).unwrap(), v2);
    let padded = format!("{start:2048}");
    assert!(decode_v2(padded.as_bytes()).is_ok());
    assert!(decode_v2(format!("{padded} ").as_bytes()).is_err());
    let mut read = payload(&s, 2, 1, None);
    read["deadline"] = Value::Null;
    assert!(decode_v2(read.to_string().as_bytes()).is_err());
}

#[test]
#[allow(
    clippy::disallowed_methods,
    reason = "synthetic operation scope uses the native epoch"
)]
fn unix_absolute_deadline_expiration_and_retained_read() {
    let scope = fixture();
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_millis() as i64;
    let time = || now;
    let domain = "unix-backend-1";
    let clock = CommandClock {
        domain: domain.into(),
        valid_from_ms: now - 1000,
        valid_until_ms: now + 30000,
    };
    let d = Dispatcher::new(&scope, "web", clock.clone(), &time).unwrap();
    for bad in [
        CommandClock {
            domain: "?".into(),
            ..clock.clone()
        },
        CommandClock {
            valid_from_ms: 0,
            ..clock.clone()
        },
        CommandClock {
            valid_until_ms: MAX_WIRE_MILLIS + 1,
            ..clock.clone()
        },
        CommandClock {
            valid_until_ms: now - 1000,
            ..clock.clone()
        },
    ] {
        assert!(Dispatcher::new(&scope, "web", bad, &time).is_err());
    }
    let deadline = now + 3000;
    let first = send(&d, &payload(&scope, 1, 1, Some((domain, deadline))))
        .unwrap()
        .unwrap();
    assert_eq!(first.deadline_ms, deadline);
    let long = send(&d, &payload(&scope, 1, 2, Some((domain, now + 20000))))
        .unwrap()
        .unwrap();
    assert!(long.deadline_ms <= long.started_at_ms + 8000);
    assert!(long.deadline_ms < now + 20000);
    let expired = Dispatcher::new(
        &scope,
        "web",
        CommandClock {
            domain: domain.into(),
            valid_from_ms: 1,
            valid_until_ms: 2,
        },
        &time,
    )
    .unwrap();
    for request in [
        payload(&scope, 1, 1, Some((domain, 1))),
        payload(&scope, 1, 1, None),
    ] {
        assert_eq!(
            send(&expired, &request).unwrap().unwrap().deadline_ms,
            deadline
        );
    }
    for (dispatcher, label, ms, expected) in [
        (&d, domain, now, Error::Deadline),
        (&d, "foreign", deadline, Error::Config),
        (&d, domain, now + 30001, Error::Config),
        (&expired, domain, 2, Error::Config),
    ] {
        assert_eq!(
            send(dispatcher, &payload(&scope, 1, 3, Some((label, ms)))).err(),
            Some(expected)
        );
        assert!(scope.snapshot([3; 16]).unwrap().is_none());
    }
    assert!(
        send(&expired, &payload(&scope, 1, 3, None))
            .unwrap()
            .is_none()
    );
}

#[test]
fn monotonic_deadlines_and_authority_are_not_refreshed() {
    let s = fixture();
    let c = crate::probeclock::new(&[1; 48][..]).unwrap();
    let d = Dispatcher::new_v2(&s, "web", &c).unwrap();
    assert!(Dispatcher::new_v2(&s, "absent", &c).is_err());
    let now = c.now_ms();
    let deadline = now + 3000;
    let start = payload(&s, 2, 5, Some((c.domain(), deadline)));
    for mut cmd in [start.clone(), payload(&s, 2, 5, None)] {
        let mut foreign = cmd.clone();
        foreign["binding"]["owner"] = json!("ab".repeat(32));
        assert_eq!(send(&d, &foreign).err(), Some(Error::Binding));
        cmd["service"] = json!("health");
        assert_eq!(send(&d, &cmd).err(), Some(Error::Binding));
    }
    for (domain, ms, expected) in [
        (c.domain(), now - 1, Error::Deadline),
        (c.domain(), now + 13000, Error::Config),
        ("other", deadline, Error::Config),
    ] {
        assert_eq!(
            send(&d, &payload(&s, 2, 5, Some((domain, ms)))).err(),
            Some(expected)
        );
    }
    assert!(send(&d, &payload(&s, 2, 5, None)).unwrap().is_none());
    for req in [
        start,
        payload(&s, 2, 5, Some((c.domain(), 1))),
        payload(&s, 2, 5, None),
    ] {
        let snapshot = send(&d, &req).unwrap().unwrap();
        assert_eq!(snapshot.deadline_ms, deadline);
        assert_eq!(snapshot.clock_domain, c.domain());
    }
    assert!(d.dispatch(br#"{"version":1}"#).is_err());
}

// The worker is held until dispatch returns. A subsequent read must see its
// real publication and settlement, even via a duplicate with a past deadline.
#[test]
fn retained_result_outlives_command_for_both_protocols() {
    use crate::{
        net::routes::TcpRoute,
        probe::{
            operation::{Backend, Observation, Registry, Worker},
            wire::Time,
        },
        qga::Context,
    };
    use std::{
        sync::{Arc, Mutex},
        time::{Duration, SystemTime},
    };
    struct Capture {
        time: Time,
        work: Mutex<Vec<(Context, Worker)>>,
    }
    impl Backend for Capture {
        fn now(&self) -> Time {
            self.time
        }
        fn admission(&self) -> Result<()> {
            Ok(())
        }
        fn dispatch(&self, ctx: Context, w: Worker) {
            self.work.lock().unwrap().push((ctx, w));
        }
    }
    let clock = crate::probeclock::new(&[7; 48][..]).unwrap();
    let now = 1_700_000_000_000;
    let ticks = clock.now_ms();
    let time = Time {
        epoch: SystemTime::UNIX_EPOCH + Duration::from_millis(now as u64),
        monotonic: clock.time_at(ticks).unwrap(),
    };
    let backend = Arc::new(Capture {
        time,
        work: Mutex::new(Vec::new()),
    });
    let f = fixture();
    let scope = Registry::new(vec![80, 8080], backend.clone())
        .bind(f.binding(), &f.services())
        .unwrap();
    let read_time = || now;
    let v1 = CommandClock {
        domain: "unix-1".into(),
        valid_from_ms: now - 1,
        valid_until_ms: now + 8000,
    };
    let unix = Dispatcher::new(&scope, "web", v1.clone(), &read_time).unwrap();
    let mono = Dispatcher::new_v2(&scope, "web", &clock).unwrap();
    for (d, version, domain, end) in [
        (&unix, 1, v1.domain.as_str(), now + 5000),
        (&mono, 2, clock.domain(), ticks + 5000),
    ] {
        let key = version as u8;
        let initial = payload(&scope, version, key, Some((domain, end)));
        let started = send(d, &initial).unwrap().unwrap();
        assert!(!started.result_ready && !started.settled);
        let (ctx, mut worker) = backend.work.lock().unwrap().pop().unwrap();
        assert!(!ctx.is_cancelled());
        let route = TcpRoute {
            local_ip: [192, 0, 2, 1].into(),
            peer_ip: [192, 0, 2, 2].into(),
            local_mac: [2, 0, 0, 0, 0, 1],
            peer_mac: [2, 0, 0, 0, 0, 2],
            local_port: 40000,
            peer_port: 80,
            any_peer_port: false,
        };
        worker.record_route(route);
        let pending = worker.publish(Ok(Observation {
            route,
            path: "/".into(),
            status: 200,
            started_at: time,
            received_at: time,
        }));
        let read = payload(&scope, version, key, None);
        let result = send(d, &read).unwrap().unwrap();
        assert!(result.result_ready && !result.settled);
        pending.settle();
        let duplicate = payload(&scope, version, key, Some((domain, 1)));
        let replay = send(d, &duplicate).unwrap().unwrap();
        assert!(replay.settled);
        assert_eq!(replay.deadline_ms, end);
        assert_eq!(replay.result.unwrap().observation.unwrap().status, 200);
        assert!(backend.work.lock().unwrap().is_empty());
    }
}
