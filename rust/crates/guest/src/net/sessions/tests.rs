use super::*;
use crate::net::packet::test_frame;
use tokio::time::advance;

// These tests exercise one shared process-wide limit.
static TEST: tokio::sync::Mutex<()> = tokio::sync::Mutex::const_new(());
fn nic() -> ProbeNic {
    ProbeNic {
        local_ip: Ipv4Addr::new(192, 0, 2, 10),
        peer_ip: Ipv4Addr::new(10, 0, 1, 4),
        local_mac: [2, 0, 0, 0, 0, 1],
        peer_mac: [2, 0, 0, 0, 0, 2],
        service_ports: vec![80, 8080],
    }
}
fn registry() -> TcpProbeSessions {
    TcpProbeSessions::new(
        &Context::default(),
        nic(),
        Instant::now() + MAX_NIC_SESSION_LIFETIME,
    )
    .unwrap()
}
fn frame(route: TcpRoute, incoming: bool, n: usize) -> Vec<u8> {
    let a = (route.local_mac, route.local_ip, route.local_port);
    let b = (route.peer_mac, route.peer_ip, route.peer_port);
    if incoming {
        test_frame(b, a, &vec![0; n])
    } else {
        test_frame(a, b, &vec![0; n])
    }
}

#[tokio::test(start_paused = true)]
async fn constructor_limits_and_cancellation_before_watchers_run() {
    let _lock = TEST.lock().await;
    let ctx = Context::default();
    let deadline = Instant::now() + Duration::from_secs(60);
    for bad in [
        ProbeNic {
            service_ports: vec![],
            ..nic()
        },
        ProbeNic {
            service_ports: vec![80, 80],
            ..nic()
        },
        ProbeNic {
            service_ports: vec![0],
            ..nic()
        },
        ProbeNic {
            local_ip: Ipv4Addr::new(169, 254, 1, 1),
            ..nic()
        },
    ] {
        assert!(TcpProbeSessions::new(&ctx, bad, deadline).is_err());
    }
    for t in [Instant::now(), deadline + MAX_NIC_SESSION_LIFETIME] {
        assert!(TcpProbeSessions::new(&ctx, nic(), t).is_err());
    }
    let r = TcpProbeSessions::new(&ctx, nic(), deadline).unwrap();
    let call = Context::default();
    assert!(matches!(r.open(&call, 22), Err(ProbeError::Session)));
    let s = r.open(&call, 80).unwrap();
    assert_eq!(s.route().local_port, PROBE_SOURCE_PORT);
    let inbound = frame(s.route(), true, 0);
    assert_eq!(r.route_incoming(&inbound), Ok(true));
    ctx.cancel();
    let failed = r.route_incoming(&inbound).unwrap_err();
    assert!(failed.is(&ProbeError::Closed) && failed.is(&ProbeError::Cancelled));
    assert!(s.lifetime().is_cancelled());
    assert!(r.open(&call, 80).is_err());
    assert!(
        s.transmit(&call, &frame(s.route(), false, 0), |_, _| async {
            panic!("closed delivery")
        })
        .await
        .is_err()
    );
    r.wait(&call).await.unwrap();
}

#[tokio::test(start_paused = true)]
async fn copied_queues_isolation_backpressure_and_retirement() {
    let _lock = TEST.lock().await;
    let ctx = Context::default();
    let r = registry();
    let a = r.open(&ctx, 80).unwrap();
    let b = r.open(&ctx, 80).unwrap();
    let left = frame(a.route(), true, 0);
    let right = frame(b.route(), true, 0);
    assert_ne!(left, right);
    let mut caller = left.clone();
    assert_eq!(r.route_incoming(&caller), Ok(true));
    caller.fill(0);
    assert_eq!(a.read_frame(&ctx).await.unwrap(), left);
    for _ in 0..64 {
        assert_eq!(r.route_incoming(&left), Ok(true))
    }
    assert_eq!(r.route_incoming(&left), Ok(false));
    a.revoke();
    assert!(a.read_frame(&ctx).await.is_err());
    a.wait(&ctx).await.unwrap();
    assert_eq!(r.route_incoming(&left), Ok(false));
    let (read, ()) = tokio::join!(biased; b.read_frame(&ctx),async{
        assert_eq!(b.read_frame(&ctx).await,Err(ProbeError::Busy));
        assert_eq!(r.route_incoming(&right),Ok(true));
    });
    assert_eq!(read.unwrap(), right);
    r.revoke();
    r.wait(&ctx).await.unwrap();
}

#[tokio::test(start_paused = true)]
async fn no_live_or_recent_tuple_reuse_across_wraparound() {
    let _lock = TEST.lock().await;
    let ctx = Context::default();
    let r = registry();
    let first = r.open(&ctx, 80).unwrap();
    let old = first.route();
    for i in 1..MAX_PROBE_SESSIONS {
        let s = r.open(&ctx, 80).unwrap();
        assert_eq!(s.route().local_port, PROBE_SOURCE_PORT + i as u16);
        s.revoke();
        s.wait(&ctx).await.unwrap();
    }
    assert!(matches!(r.open(&ctx, 80), Err(ProbeError::Capacity)));
    first.revoke();
    first.wait(&ctx).await.unwrap();
    advance(TUPLE_QUARANTINE - Duration::from_secs(1)).await;
    assert!(matches!(r.open(&ctx, 80), Err(ProbeError::Capacity)));
    advance(Duration::from_secs(1)).await;
    let fresh = r.open(&ctx, 8080).unwrap();
    assert_eq!(fresh.route().local_port, old.local_port);
    assert_eq!(r.route_incoming(&frame(old, true, 0)), Ok(false));
    first.revoke();
    assert!(first.read_frame(&ctx).await.is_err());
    let inbound = frame(fresh.route(), true, 0);
    assert_eq!(r.route_incoming(&inbound), Ok(true));
    assert_eq!(fresh.read_frame(&ctx).await.unwrap(), inbound);
    r.revoke();
    r.wait(&ctx).await.unwrap();
}

#[tokio::test(start_paused = true)]
async fn registry_capacity_remains_charged_while_delivery_is_pending() {
    let _lock = TEST.lock().await;
    let ctx = Context::default();
    let registries: Vec<_> = (0..8).map(|_| registry()).collect();
    let r = &registries[0];
    let all: Vec<_> = (0..8).map(|_| r.open(&ctx, 80).unwrap()).collect();
    assert!(matches!(r.open(&ctx, 80), Err(ProbeError::Capacity)));
    let send = frame(all[0].route(), false, 0);
    let other = frame(all[1].route(), false, 0);
    let call = Context::default();
    let outcome = all[0]
        .transmit(&call, &send, |bounded, owned| {
            let call = &call;
            let all = &all;
            let ctx = &ctx;
            let send = &send;
            let other = &other;
            async move {
                assert_eq!(&owned, send);
                assert_eq!(
                    all[1]
                        .transmit(ctx, other, |_, _| async { panic!("overlap") })
                        .await,
                    Err(ProbeError::Busy)
                );
                call.cancel();
                bounded.cancelled().await;
                tokio::task::yield_now().await;
                assert!(r.lifetime().is_cancelled());
                assert!(matches!(
                    TcpProbeSessions::new(ctx, nic(), Instant::now() + MAX_NIC_SESSION_LIFETIME),
                    Err(ProbeError::Capacity)
                ));
                let pending = r.wait(ctx).await.unwrap_err();
                assert!(pending.is(&ProbeError::DrainPending) && pending.is(&ProbeError::Deadline));
                Ok(())
            }
        })
        .await;

    let late = outcome.unwrap_err();
    assert!(late.is(&ProbeError::Closed) && late.is(&ProbeError::Cancelled));
    r.wait(&ctx).await.unwrap();
    let replacement = registry();
    replacement.revoke();
    replacement.wait(&ctx).await.unwrap();
    for reg in registries {
        reg.revoke();
        reg.wait(&ctx).await.unwrap();
    }
}

#[tokio::test(start_paused = true)]
async fn invalid_ownership_or_failed_delivery_revokes_all_sessions() {
    let _lock = TEST.lock().await;
    let ctx = Context::default();
    for mode in 0..5 {
        let r = registry();
        let a = r.open(&ctx, 80).unwrap();
        let b = r.open(&ctx, 8080).unwrap();
        let bad = TcpRoute {
            local_port: 1,
            ..a.route()
        };
        match mode {
            0 => assert!(r.route_incoming(&frame(bad, true, 0)).is_err()),
            1 => assert!(r.route_incoming(&[0; 8]).is_err()),
            2 => assert!(
                a.transmit(&ctx, &frame(b.route(), false, 0), |_, _| async {
                    panic!("wrong session")
                })
                .await
                .is_err()
            ),
            3 => assert_eq!(
                a.transmit(&ctx, &frame(a.route(), false, 0), |_, _| async {
                    Err(ProbeError::Delivery)
                })
                .await,
                Err(ProbeError::Delivery)
            ),
            _ => {
                let task = tokio::spawn(async move {
                    a.transmit(
                        &Context::default(),
                        &frame(a.route(), false, 0),
                        |_, _| async { panic!("fixture") },
                    )
                    .await
                });
                assert!(task.await.unwrap_err().is_panic());
            }
        }
        assert!(r.lifetime().is_cancelled());
        r.wait(&ctx).await.unwrap();
    }
}

#[tokio::test(start_paused = true)]
async fn separate_clocks_and_retired_connection_budgets() {
    let _lock = TEST.lock().await;
    let ctx = Context::default();
    for n in [0, 1024] {
        let r = registry();
        let a = r.open(&ctx, 80).unwrap();
        let b = r.open(&ctx, 80).unwrap();
        let first = frame(a.route(), true, n);
        let second = frame(b.route(), true, n);
        advance(MAX_PROBE_SESSION_LIFETIME).await;
        a.wait(&ctx).await.unwrap();
        b.wait(&ctx).await.unwrap();
        let max = MAX_SESSION_FRAMES.min(MAX_SESSION_BYTES / first.len());
        for _ in 0..max {
            assert_eq!(r.route_incoming(&first), Ok(false));
            assert_eq!(r.route_incoming(&second), Ok(false));
        }
        assert_eq!(r.route_incoming(&first), Err(ProbeError::Capacity));
        r.wait(&ctx).await.unwrap();
    }
}

#[tokio::test(start_paused = true)]
async fn per_call_deadlines_do_not_extend_or_consume_admission() {
    let _lock = TEST.lock().await;
    let ctx = Context::default();
    let r = registry();
    let short = Context::until(Instant::now() + Duration::from_secs(2));
    let left = r.open(&short, 80).unwrap();
    let right = r.open(&ctx, 80).unwrap();
    let read = Context::until(Instant::now() + Duration::from_secs(1));
    assert_eq!(left.read_frame(&read).await, Err(ProbeError::Deadline));
    let out = frame(left.route(), false, 0);
    left.transmit(&ctx, &out, |bounded, data| {
        assert_eq!(data, out);
        assert_eq!(bounded.deadline(), short.deadline());
        async { Ok(()) }
    })
    .await
    .unwrap();
    left.wait(&ctx).await.unwrap();
    assert!(!right.lifetime().is_cancelled());
    let (read, ()) = tokio::join!(biased; right.read_frame(&ctx),async{right.revoke();});
    assert!(read.unwrap_err().is(&ProbeError::Closed));
    right.wait(&ctx).await.unwrap();
    assert!(!r.lifetime().is_cancelled());
    r.revoke();
    r.wait(&ctx).await.unwrap();
}

#[tokio::test(start_paused = true)]
async fn abandoned_delivery_retains_watcher_until_drained() {
    let _lock = TEST.lock().await;
    let ctx = Context::default();
    let registry = registry();
    let session = registry.open(&ctx, 80).unwrap();
    let packet = frame(session.route(), false, 0);
    let mut entered = false;
    tokio::select! {
        biased;
        _=session.transmit(&ctx,&packet,|_,_|{
            entered=true;
            std::future::pending()
        })=>panic!("delivery cannot finish"),
        _=std::future::ready(())=>{}
    }
    assert!(entered);
    assert!(registry.lifetime().is_cancelled());
    // On this single-thread runtime the watcher has not been polled yet.
    assert_eq!(
        session
            .registry
            .state
            .lock()
            .unwrap()
            .record(&session.lease)
            .unwrap()
            .inflight,
        1
    );
    registry.wait(&ctx).await.unwrap();
    session.wait(&ctx).await.unwrap();
}
