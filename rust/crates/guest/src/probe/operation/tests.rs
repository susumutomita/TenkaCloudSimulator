#![allow(
    clippy::disallowed_methods,
    reason = "synthetic local observer tests with a controlled clock"
)]
use super::*;
use crate::probe::scope::Scope;
use crate::probe::scope::{Binding, Service};
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::SystemTime;

struct Memory {
    now: Mutex<Time>,
    closed: AtomicBool,
    calls: Mutex<Vec<(Context, Worker)>>,
}
impl Backend for Memory {
    fn now(&self) -> Time {
        *self.now.lock().unwrap()
    }
    fn admission(&self) -> Result<()> {
        if self.closed.load(Ordering::Acquire) {
            Err(Error::Closed)
        } else {
            Ok(())
        }
    }
    fn dispatch(&self, ctx: Context, w: Worker) {
        self.calls.lock().unwrap().push((ctx, w));
    }
}
fn setup() -> (Arc<Memory>, Registry, Scope) {
    let memory = Arc::new(Memory {
        now: Mutex::new(Time {
            epoch: SystemTime::now(),
            monotonic: Instant::now(),
        }),
        closed: AtomicBool::new(false),
        calls: Mutex::new(Vec::new()),
    });
    let reg = Registry::new(vec![80], memory.clone());
    let scope = reg
        .bind(
            Binding {
                owner: [1; 32],
                deployment: [2; 32],
                lease: [3; 32],
                backend_incarnation: [4; 32],
            },
            &[Service {
                name: "web".into(),
                port: 80,
                path: "/".into(),
            }],
        )
        .unwrap();
    (memory, reg, scope)
}

#[tokio::test]
async fn result_is_distinct_from_settlement() {
    let (memory, reg, scope) = setup();
    let d = memory.now().monotonic + Duration::from_secs(20);
    let handle = scope
        .start(Some(Deadline::Monotonic(d)), [1; 16], "web")
        .unwrap();
    let duplicate = scope.start(None, [1; 16], "web").unwrap();
    assert!(handle.same(&duplicate));
    let (ctx, mut work) = memory.calls.lock().unwrap().pop().unwrap();
    assert!(memory.calls.lock().unwrap().is_empty());
    assert_eq!(
        ctx.deadline().unwrap().into_std(),
        memory.now().monotonic + OBSERVATION_TIMEOUT
    );
    let cancelled = Context::default();
    cancelled.cancel();
    assert!(matches!(
        handle.wait_result(&cancelled).await,
        Err(Error::Cancelled)
    ));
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
    work.record_route(route);
    work.record_route(TcpRoute {
        local_port: 40001,
        ..route
    });
    assert_eq!(handle.snapshot().route, Some(route));
    let pending = work.publish(Err(Error::Deadline));
    assert!(matches!(
        handle.wait_result(&cancelled).await.unwrap().result,
        Some(Err(Error::Deadline))
    ));
    assert!(matches!(
        handle.wait_settlement(&cancelled).await,
        Err(DrainPending(Error::Cancelled))
    ));
    memory.closed.store(true, Ordering::Release);
    let same = reg.bind(scope.binding(), &scope.services()).unwrap();
    assert!(!same.wire_snapshot([1; 16]).unwrap().unwrap().settled);
    pending.settle();
    handle.wait_settlement(&cancelled).await.unwrap();
    let mut record = same.wire_snapshot([1; 16]).unwrap().unwrap();
    assert!(record.settled);
    record.route.as_mut().unwrap().local_port = 1;
    assert_eq!(
        scope
            .wire_snapshot([1; 16])
            .unwrap()
            .unwrap()
            .route
            .unwrap()
            .local_port,
        40000
    );
}

#[test]
fn only_full_registry_evicts_expired_scoped_settlements() {
    let (memory, reg, scope) = setup();
    let deadline = memory.now().monotonic + Duration::from_secs(12);
    for i in 1..MAX_PROBE_SESSIONS as u128 {
        scope
            .start(Some(Deadline::Monotonic(deadline)), i.to_be_bytes(), "web")
            .unwrap();
    }
    let pending = memory
        .calls
        .lock()
        .unwrap()
        .remove(1)
        .1
        .publish(Err(Error::Closed));
    memory
        .calls
        .lock()
        .unwrap()
        .remove(0)
        .1
        .publish(Err(Error::Closed))
        .settle();
    let raw = [253; 16];
    reg.start(&Context::default(), raw, 80, "/").unwrap();
    memory
        .calls
        .lock()
        .unwrap()
        .pop()
        .unwrap()
        .1
        .publish(Err(Error::Closed))
        .settle();
    let next = [254; 16];
    assert!(matches!(scope.start(None, next, "web"), Err(Error::Config)));

    memory.now.lock().unwrap().monotonic = deadline + RETENTION - Duration::from_nanos(1);
    assert!(matches!(
        reg.start(&Context::default(), next, 80, "/"),
        Err(Error::Capacity)
    ));
    memory.now.lock().unwrap().monotonic += Duration::from_nanos(1);
    reg.start(&Context::default(), next, 80, "/").unwrap();
    assert!(scope.snapshot(1u128.to_be_bytes()).unwrap().is_none());
    assert!(
        !scope
            .snapshot(2u128.to_be_bytes())
            .unwrap()
            .unwrap()
            .operation
            .settled
    );
    assert!(reg.lookup(raw).unwrap().snapshot().settled);
    pending.settle();
    assert!(matches!(
        scope.start(
            Some(Deadline::Monotonic(deadline)),
            1u128.to_be_bytes(),
            "web"
        ),
        Err(Error::Deadline)
    ));
}

#[test]
fn one_dispatch_for_racing_starts_and_no_adoption() {
    let (memory, _, scope) = setup();
    let deadline = memory.now().monotonic + OBSERVATION_TIMEOUT;
    std::thread::scope(|threads| {
        for _ in 0..16 {
            threads.spawn(|| {
                scope
                    .start(Some(Deadline::Monotonic(deadline)), [4; 16], "web")
                    .unwrap();
            });
        }
    });
    assert_eq!(memory.calls.lock().unwrap().len(), 1);
    let caller = Context::until(deadline.into());
    caller.cancel();
    assert!(matches!(
        scope.start_context(&caller, [5; 16], "web"),
        Err(Error::Cancelled)
    ));
    assert!(scope.snapshot([5; 16]).unwrap().is_none());
}

#[test]
fn rejected_observer_is_retained_but_never_dispatched() {
    let (memory, reg, scope) = setup();
    let failed = reg.start(&Context::default(), [1; 16], 81, "/").unwrap();
    let snapshot = failed.snapshot();
    assert!(snapshot.settled && matches!(snapshot.result, Some(Err(Error::Config))));
    memory.closed.store(true, Ordering::Release);
    let deadline = memory.now().monotonic + OBSERVATION_TIMEOUT;
    let key = [2; 16];
    let rejected = scope
        .start(Some(Deadline::Monotonic(deadline)), key, "web")
        .unwrap();
    assert!(rejected.snapshot().settled);
    assert_eq!(rejected.snapshot().result, Some(Err(Error::Closed)));
    assert!(scope.start(None, key, "web").unwrap().same(&rejected));
    assert!(memory.calls.lock().unwrap().is_empty());
}

#[tokio::test]
async fn pending_join_preserves_deadline_reason() {
    let (_, _, scope) = setup();
    let end = Instant::now() + Duration::from_secs(3);
    let op = scope
        .start(Some(Deadline::Monotonic(end)), [2; 16], "web")
        .unwrap();
    let expired = Context::until(tokio::time::Instant::now());
    let err = op.wait_settlement(&expired).await.unwrap_err();
    assert!(err.is(Error::DrainPending) && err.is(Error::Deadline) && !err.is(Error::Cancelled));
}

#[test]
fn epoch_deadline_is_not_a_monotonic_clock_reading() {
    let clock = crate::probeclock::new(&[9; 48][..]).unwrap();
    let (memory, _, scope) = setup();
    let origin = memory.now();
    let ms = origin
        .epoch
        .duration_since(SystemTime::UNIX_EPOCH)
        .unwrap()
        .as_millis() as i64;
    for (key, delta, wall_only) in [([1; 16], 2000, true), ([2; 16], 20000, false)] {
        let handle = scope
            .start(Some(Deadline::Epoch(ms + delta)), key, "web")
            .unwrap();
        assert_eq!(handle.snapshot().deadline_epoch_only, wall_only);
        assert_eq!(
            scope.wire_snapshot(key).unwrap().unwrap().deadline_ms,
            ms + delta.min(8000)
        );
        assert_eq!(scope.wire_snapshot_v2(key, &clock).is_err(), wall_only);
    }
}

#[test]
fn epoch_retention_tracks_wall_time_even_if_timeout_was_shorter() {
    let (memory, reg, scope) = setup();
    let origin = memory.now();
    let ms = origin
        .epoch
        .duration_since(SystemTime::UNIX_EPOCH)
        .unwrap()
        .as_millis() as i64;
    scope
        .start(Some(Deadline::Epoch(ms + 20_000)), [1; 16], "web")
        .unwrap();
    memory
        .calls
        .lock()
        .unwrap()
        .pop()
        .unwrap()
        .1
        .publish(Err(Error::Closed))
        .settle();
    for i in 1..MAX_PROBE_SESSIONS as u128 {
        reg.start(&Context::default(), i.to_be_bytes(), 80, "/")
            .unwrap();
    }
    memory.now.lock().unwrap().monotonic += Duration::from_secs(120);
    assert!(matches!(
        reg.start(&Context::default(), [2; 16], 80, "/"),
        Err(Error::Capacity)
    ));
    assert!(scope.snapshot([1; 16]).unwrap().is_some());
    memory.now.lock().unwrap().epoch += Duration::from_secs(80);
    reg.start(&Context::default(), [2; 16], 80, "/").unwrap();
    assert!(scope.snapshot([1; 16]).unwrap().is_none());
}
