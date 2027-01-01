use super::*;
use std::{
    sync::atomic::{AtomicBool, AtomicU16, Ordering::SeqCst},
    time::SystemTime,
};
use tokio::io::{AsyncReadExt, AsyncWriteExt, DuplexStream, duplex};

#[derive(Default)]
struct Memory {
    blocked_close: bool,
    blocked_commit: bool,
    malformed: bool,
    drain_error: Option<Error>,
    next: AtomicU16,
    child_closed: AtomicBool,
    committed: AtomicBool,
    nic: Context,
    gate: Context,
    waiting: Context,
}
struct Session(TcpRoute, Arc<Memory>);
impl Child for Session {
    type Stream = DuplexStream;
    fn route(&self) -> TcpRoute {
        self.0
    }
    fn admission(&self) -> Result<()> {
        Ok(())
    }
    async fn dial(&self, _: &Context) -> Result<Self::Stream> {
        let (stream, mut peer) = duplex(512);
        let malformed = self.1.malformed;
        tokio::spawn(async move {
            let expected =
                b"GET /healthz HTTP/1.1\r\nHost: 192.0.2.5:8080\r\nConnection: close\r\n\r\n";
            let mut buf = [0; 128];
            let n = peer.read(&mut buf).await.unwrap();
            assert_eq!(&buf[..n], expected);
            let response: &[u8] = if malformed {
                b"invalid\r\n\r\n"
            } else {
                b"HTTP/1.1 503 Busy\r\nContent-Length: 900\r\n\r\n"
            };
            peer.write_all(response).await.unwrap();
            // No body; wait for child disposal.
            let _ = peer.read(&mut buf).await;
        });
        Ok(stream)
    }
    async fn drain(self, _: &Context) -> Result<()> {
        if self.1.blocked_close {
            self.1.waiting.cancel();
            self.1.gate.cancelled().await;
        }
        self.1.child_closed.store(true, SeqCst);
        self.1.drain_error.map_or(Ok(()), Err)
    }
}
impl Transport for Memory {
    type Probe = Session;
    type Permit = ();
    fn now(&self) -> Time {
        Time {
            epoch: SystemTime::UNIX_EPOCH + Duration::from_secs(10),
            monotonic: Instant::now().into_std(),
        }
    }
    fn allowed(&self, p: u16) -> bool {
        p == 8080
    }
    fn lifetime(&self) -> &Context {
        &self.nic
    }
    fn admission(&self) -> Result<()> {
        if self.nic.is_cancelled() {
            Err(Error::Closed)
        } else {
            Ok(())
        }
    }
    async fn open(self: Arc<Self>, _: &Context, port: u16) -> Result<Session> {
        Ok(Session(
            TcpRoute {
                local_ip: [192, 0, 2, 4].into(),
                peer_ip: [192, 0, 2, 5].into(),
                local_mac: [2; 6],
                peer_mac: [4; 6],
                local_port: 40000 + self.next.fetch_add(1, SeqCst),
                peer_port: port,
                any_peer_port: false,
            },
            self,
        ))
    }
    async fn admit(&self, _: &Context, _: u16, _: u16) -> Result<()> {
        Ok(())
    }
    async fn commit(&self, c: &Context, o: &Observation) -> Result<()> {
        assert!(self.child_closed.load(SeqCst));
        assert_eq!(o.status, 503);
        assert_eq!(o.path, "/healthz");
        if self.blocked_commit {
            self.waiting.cancel();
            self.gate.cancelled().await;
        }
        check(c)?;
        self.admission()?;
        self.committed.store(true, SeqCst);
        Ok(())
    }
}
fn new(m: &Arc<Memory>) -> Observer<Memory> {
    Observer::new(m.clone(), 8080, "/healthz").unwrap()
}

#[tokio::test(start_paused = true)]
async fn memory_only_observation() {
    let _guard = super::super::SLOT_TEST.lock().await;
    // One scenario at a time: these intentionally share all eight process slots.
    let m = Arc::new(Memory::default());
    assert!(Observer::new(m.clone(), 8081, "/").is_err());
    assert!(Observer::new(m.clone(), 8080, "/other").is_err());
    let o = new(&m);
    let c = Context::default();
    assert_eq!(o.wait(&c).await, Err(WaitError::Config));
    let cancelled = Context::default();
    cancelled.cancel();
    assert_eq!(o.observe(&cancelled).await, Err(Error::Cancelled));
    let other = new(&m);
    let (a, b) = tokio::join!(o.observe(&c), other.observe(&c));
    assert_ne!(a.unwrap().route, b.unwrap().route);
    assert!(m.committed.load(SeqCst));
    assert_eq!(o.observe(&c).await, Err(Error::Capacity));
    o.wait(&cancelled).await.unwrap();
    for owner_cap in [false, true] {
        let deadline = Instant::now() + Duration::from_secs(3);
        let capped = Context::until(deadline);
        let m = Arc::new(Memory {
            blocked_commit: true,
            nic: if owner_cap {
                capped.clone()
            } else {
                Context::default()
            },
            ..Default::default()
        });
        let o = new(&m);
        let parent = if owner_cap { &c } else { &capped };
        assert_eq!(o.observe(parent).await, Err(Error::Deadline));
        assert_eq!(Instant::now(), deadline);
        m.gate.cancel();
        o.wait(&c).await.unwrap();
        assert!(!m.committed.load(SeqCst));
    }
    registry_retains_debt().await;
    successful_wire_observation().await;
    let malformed = Arc::new(Memory {
        malformed: true,
        ..Default::default()
    });
    assert!(new(&malformed).observe(&c).await.is_err());
    assert!(!malformed.committed.load(SeqCst));
    assert!(malformed.child_closed.load(SeqCst));

    let failed = Arc::new(Memory {
        malformed: true,
        drain_error: Some(Error::DrainUncertain),
        ..Default::default()
    });
    let error = new(&failed).observe(&c).await.unwrap_err();
    assert!(error.contains(Error::HttpResponse));
    assert!(error.contains(Error::DrainUncertain));
    assert!(!failed.committed.load(SeqCst));

    for blocked_close in [false, true] {
        let m = Arc::new(Memory {
            blocked_close,
            blocked_commit: !blocked_close,
            ..Default::default()
        });
        let mut observers = Vec::new();
        for _ in 0..8 {
            let o = new(&m);
            let start = Instant::now();
            assert_eq!(o.observe(&c).await, Err(Error::Deadline));
            assert_eq!(Instant::now() - start, OBSERVATION_TIMEOUT);
            observers.push(o);
        }
        assert_eq!(new(&m).observe(&c).await, Err(Error::Capacity));
        assert_eq!(
            observers[0].wait(&c).await,
            Err(WaitError::Pending(DrainPending(Error::Deadline)))
        );
        m.gate.cancel();
        for o in observers {
            o.wait(&c).await.unwrap();
        }
        assert!(!m.committed.load(SeqCst));
    }
    let m = Arc::new(Memory {
        blocked_commit: true,
        ..Default::default()
    });
    let o = new(&m);
    let (result, ()) = tokio::join!(o.observe(&c), async {
        m.waiting.cancelled().await;
        m.nic.cancel();
    });
    assert_eq!(result, Err(Error::Cancelled));
    m.gate.cancel();
    o.wait(&c).await.unwrap();
    assert!(!m.committed.load(SeqCst));
}

async fn registry_retains_debt() {
    use crate::probe::operation::Registry;
    let owner = Arc::new(Memory {
        blocked_close: true,
        ..Default::default()
    });
    let registry = Registry::new(vec![8080], Arc::new(Persistent(owner.clone())));
    let c = Context::default();
    let op = registry.start(&c, [1; 16], 8080, "/healthz").unwrap();
    let timed_out = op.wait_result(&c).await.unwrap();
    assert_eq!(timed_out.result, Some(Err(Error::Deadline)));
    assert_eq!(timed_out.route.unwrap().local_port, 40000);
    assert!(!timed_out.settled);
    owner.gate.cancel();
    op.wait_settlement(&c).await.unwrap();
    assert!(op.snapshot().settled);
    assert_eq!(op.snapshot().result, timed_out.result);
    assert!(!owner.committed.load(SeqCst));
    assert!(
        registry
            .start(&c, [1; 16], 8080, "/healthz")
            .unwrap()
            .same(&op)
    );
    assert_eq!(owner.next.load(SeqCst), 1);
}

#[test]
fn dispatch_without_entered_runtime_is_retained_failure() {
    use crate::probe::operation::Registry;
    let m = Arc::new(Memory::default());
    let registry = Registry::new(vec![8080], Arc::new(Persistent(m.clone())));
    let op = registry
        .start(&Context::default(), [2; 16], 8080, "/healthz")
        .unwrap();
    assert_eq!(op.snapshot().result, Some(Err(Error::Closed)));
    assert!(op.snapshot().settled);
    assert!(registry.lookup([2; 16]).unwrap().same(&op));
    assert_eq!(m.next.load(SeqCst), 0);
}
async fn successful_wire_observation() {
    use crate::probe::{
        operation::Registry,
        scope::{Binding, Service},
    };
    let registry = Registry::new(
        vec![8080],
        Arc::new(Persistent(Arc::new(Memory::default()))),
    );
    let scope = registry
        .bind(
            Binding {
                owner: [1; 32],
                deployment: [2; 32],
                lease: [3; 32],
                backend_incarnation: [4; 32],
            },
            &[Service {
                name: "health".into(),
                port: 8080,
                path: "/healthz".into(),
            }],
        )
        .unwrap();
    let ctx = Context::until(Instant::now() + Duration::from_secs(4));
    let op = scope.start_context(&ctx, [3; 16], "health").unwrap();
    op.wait_settlement(&ctx).await.unwrap();
    let snap = scope.wire_snapshot([3; 16]).unwrap().unwrap();
    assert!(snap.settled);
    let received = snap.result.unwrap().observation.unwrap();
    assert_eq!(received.status, 503);
    assert_eq!(received.route.local_port, 40000);
    assert_eq!(Some(received.route), snap.route);
}
#[test]
fn direct_observation_without_runtime_does_not_consume() {
    use std::{
        pin::pin,
        task::{Context as Task, Poll, Waker},
    };
    let owner = Arc::new(Memory::default());
    let o = new(&owner);
    let ctx = Context::default();
    let mut call = pin!(o.observe(&ctx));
    assert_eq!(
        call.as_mut().poll(&mut Task::from_waker(Waker::noop())),
        Poll::Ready(Err(Error::Closed))
    );
    assert!(o.started.get().is_none());
    assert_eq!(owner.next.load(SeqCst), 0);
}

#[tokio::test(start_paused = true)]
async fn construction_failure_is_settled_before_return() {
    use crate::probe::operation::Registry;
    let owner = Arc::new(Memory::default());
    let registry = Registry::new(vec![8081], Arc::new(Persistent(owner.clone())));
    let op = registry
        .start(&Context::default(), [2; 16], 8081, "/healthz")
        .unwrap();
    let snap = op.snapshot();
    assert!(snap.settled);
    assert_eq!(snap.result, Some(Err(Error::Config)));
    assert_eq!(owner.next.load(SeqCst), 0);
}
