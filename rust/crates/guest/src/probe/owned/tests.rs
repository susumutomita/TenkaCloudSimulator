use super::*;
use crate::net::{packet::test_frame, sessions::PROBE_SOURCE_PORT};
use std::{
    sync::atomic::{AtomicUsize, Ordering::SeqCst},
    time::{Duration, SystemTime},
};
#[derive(Default)]
struct Memory {
    closes: AtomicUsize,
    entered: Context,
    closed: Context,
    release: Context,
    stall: bool,
    failed: bool,
    mode: AtomicUsize,
    sent: Mutex<Vec<Vec<u8>>>,
}
impl Resource for Memory {
    fn admit_exchange(&self, _: &Context, _: u16, _: u16) -> Result<Permit> {
        Ok(Box::new(|| {}))
    }
    fn transact(
        &self,
        _: &Context,
        inspection: Acceptance<'_>,
        apply: &mut dyn FnMut() -> Outcome,
    ) -> Outcome {
        assert_eq!(inspection.nic.service_ports, [80]);
        assert!(inspection.descriptor.is_none());
        match self.mode.load(SeqCst) {
            1 => Ok(()),
            2 => {
                apply()?;
                apply()
            }
            3 => {
                apply()?;
                Err(Failure::new(Error::Io))
            }
            4 => {
                apply()?;
                panic!("provider interrupted")
            }
            5 => Err(Failure::new(Error::Closed)),
            _ => apply(),
        }
    }
    async fn read(&self, _: &mut [u8]) -> Result<usize> {
        self.entered.cancel();
        self.closed.cancelled().await;
        self.release.cancelled().await;
        Ok(0)
    }
    async fn writable(&self) -> Result<()> {
        Ok(())
    }
    fn deliver(&self, packet: &[u8]) -> Result<bool> {
        let mut sent = self.sent.lock().unwrap();
        sent.push(packet.to_vec());
        // The first guess that there is room is wrong.
        Ok(sent.len() > 1)
    }
    async fn close(&self) -> Result<()> {
        self.closes.fetch_add(1, SeqCst);
        self.closed.cancel();
        if self.stall {
            self.release.cancelled().await;
        }
        if self.failed { Err(Error::Io) } else { Ok(()) }
    }
}
fn parent() -> Context {
    Context::until(Instant::now() + Duration::from_secs(30))
}
fn config() -> Config {
    Config {
        nic: ProbeNic {
            local_ip: [192, 0, 2, 5].into(),
            peer_ip: [192, 0, 2, 7].into(),
            local_mac: [2; 6],
            peer_mac: [4; 6],
            service_ports: vec![80],
        },
        paths: vec!["/healthz".into()],
        evidence_limit: 2,
    }
}
fn observation(status: i32) -> Observation {
    let now = crate::probe::wire::Time {
        epoch: SystemTime::UNIX_EPOCH,
        monotonic: Instant::now().into_std(),
    };
    Observation {
        status,
        path: "/healthz".into(),
        route: config().route(80, PROBE_SOURCE_PORT),
        started_at: now,
        received_at: now,
    }
}
#[tokio::test(start_paused = true)]
async fn policy_and_rolling_evidence() {
    let _guard = SLOT_TEST.lock().await;
    let ctx = Context::default();
    let m = Arc::new(Memory::default());
    assert!(Session::new(&ctx, m.clone(), config()).is_err());
    let mut bad = config();
    bad.paths.push("/invalid".into());
    assert!(Session::new(&parent(), m.clone(), bad).is_err());
    assert_eq!(m.closes.load(SeqCst), 0);
    let s = Session::new(&parent(), m.clone(), config()).unwrap();
    let r = observation(200).route;
    let frame = test_frame(
        (r.peer_mac, r.peer_ip, r.peer_port),
        (r.local_mac, r.local_ip, r.local_port),
        b"",
    );
    s.commit_frame(&ctx, TcpDirection::FromPeer, &frame, || Ok(()))
        .await
        .unwrap();
    for (dir, raw) in [
        (TcpDirection::ToPeer, &frame[..]),
        (TcpDirection::FromPeer, &[1, 2][..]),
    ] {
        assert!(
            s.commit_frame(&ctx, dir, raw, || panic!("unexpected apply"))
                .await
                .is_err()
        );
    }
    for status in [100, 200, 503] {
        s.commit(&ctx, observation(status)).await.unwrap();
    }
    let mut evidence = s.evidence(&ctx).await.unwrap();
    assert_eq!(evidence, [observation(200), observation(503)]);
    evidence[1].status = 400;
    let mut wrong = observation(200);
    wrong.path = "/".into();
    assert!(s.commit(&ctx, wrong).await.is_err());
    let out = test_frame(
        (r.local_mac, r.local_ip, r.local_port),
        (r.peer_mac, r.peer_ip, r.peer_port),
        b"",
    );
    s.send(&ctx, &out).await.unwrap();
    assert_eq!(m.sent.lock().unwrap().len(), 2, "one try without room");
    m.mode.store(5, SeqCst);
    assert!(s.commit(&ctx, observation(204)).await.is_err());
    assert!(s.send(&ctx, &out).await.is_err());
    assert!(!s.lifetime().is_cancelled());
    s.revoke();
    s.close().await.unwrap();
    assert_eq!(s.evidence(&ctx).await.unwrap()[1].status, 503);
    assert_eq!(m.closes.load(SeqCst), 1);
    m.mode.store(0, SeqCst);
    assert!(s.send(&ctx, &out).await.is_err());
    assert_eq!(m.sent.lock().unwrap().len(), 2, "nothing without authority");
}
#[tokio::test(start_paused = true)]
async fn provider_failures_revoke_and_restore() {
    let _guard = SLOT_TEST.lock().await;
    for mode in [1, 2, 3, 4] {
        let m = Arc::new(Memory::default());
        let s = Session::new(&parent(), m.clone(), config()).unwrap();
        s.commit(&parent(), observation(201)).await.unwrap();
        m.mode.store(mode, SeqCst);
        let other = s.clone();
        let obs = observation(202);
        let result = tokio::spawn(async move { other.commit(&parent(), obs).await }).await;
        if mode == 4 {
            assert!(result.unwrap_err().is_panic());
        } else {
            assert!(result.unwrap().is_err());
        }
        assert!(s.lifetime().is_cancelled());
        s.wait(&parent()).await.unwrap();
        let rows = s.evidence(&parent()).await.unwrap();
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].status, 201);
    }
}
#[tokio::test(start_paused = true)]
async fn closure_joins_facade_and_lifetime_expires() {
    let _guard = SLOT_TEST.lock().await;
    for stall in [false, true] {
        let m = Arc::new(Memory {
            stall,
            ..Default::default()
        });
        let s = Session::new(&parent(), m.clone(), config()).unwrap();
        let p = s.clone();
        let read = tokio::spawn(async move { p.read(&mut [0]).await });
        m.entered.cancelled().await;
        if stall {
            s.revoke();
        }
        m.closed.cancelled().await;
        assert_eq!(s.wait(&parent()).await, Err(Error::Deadline));
        assert_eq!(SLOTS.available_permits(), 7);
        m.release.cancel();
        assert_eq!(read.await.unwrap(), Ok(0));
        s.wait(&parent()).await.unwrap();
        assert_eq!(SLOTS.available_permits(), 8);
    }
}
#[tokio::test(start_paused = true)]
async fn failed_close_keeps_debt() {
    let _guard = SLOT_TEST.lock().await;
    let mut sessions = Vec::new();
    for i in 0..8 {
        let m = Arc::new(Memory {
            failed: i == 0,
            ..Default::default()
        });
        sessions.push(Session::new(&parent(), m, config()).unwrap());
    }
    assert!(matches!(
        Session::new(&parent(), Arc::new(Memory::default()), config()),
        Err(Error::Capacity)
    ));
    for (i, s) in sessions.into_iter().enumerate() {
        assert_eq!(
            s.close().await,
            if i == 0 {
                Err(Error::DrainUncertain)
            } else {
                Ok(())
            }
        );
        assert_eq!(
            s.close_result(),
            Some(if i == 0 { Err(Error::Io) } else { Ok(()) })
        );
    }
    assert_eq!(SLOTS.available_permits(), 7);
    SLOTS.add_permits(1); // Remove only this inert fixture's simulated debt.
}

#[tokio::test(start_paused = true)]
async fn gate_wait_and_child_cancel_are_independent_from_resource_revocation() {
    let _guard = SLOT_TEST.lock().await;
    let session = Session::new(&parent(), Arc::new(Memory::default()), config()).unwrap();
    let gate = session.gate.lock().await;
    assert_eq!(session.close_result(), None);
    let deadline = Context::until(Instant::now() + Duration::from_secs(1));
    assert_eq!(session.evidence(&deadline).await, Err(Error::Deadline));
    drop(gate);
    let r = observation(200).route;
    let frame = test_frame(
        (r.peer_mac, r.peer_ip, r.peer_port),
        (r.local_mac, r.local_ip, r.local_port),
        b"",
    );
    let child = parent();
    let result = session
        .inject(
            &child,
            &frame,
            || Ok(()),
            || {
                child.cancel();
                Ok(())
            },
        )
        .await;
    assert!(result.unwrap_err().contains(Error::Cancelled));
    assert!(!session.lifetime().is_cancelled());
    let result = session
        .commit_frame(&parent(), TcpDirection::FromPeer, &frame, || Err(Error::Io))
        .await;
    assert!(result.unwrap_err().contains(Error::Io));
    assert!(session.lifetime().is_cancelled());
    session.wait(&parent()).await.unwrap();
    assert_eq!(session.close_result(), Some(Ok(())));
}
