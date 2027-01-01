use super::*;
use std::{
    sync::atomic::{AtomicBool, AtomicUsize, Ordering::SeqCst},
    time::{Duration, SystemTime},
};
use tokio::io::{AsyncReadExt, DuplexStream, duplex};

#[derive(Default)]
struct Mock {
    response: &'static [u8],
    delay_close: bool,
    delay_accept: bool,
    terminal: Option<Result<Terminal>>,
    channel: Context,
    original: Context,
    entered: Context,
    gate: Context,
    attempted: AtomicUsize,
    accepted: AtomicBool,
}
fn normal() -> Mock {
    Mock {
        response: b"HTTP/1.1 302 Found\r\nLocation: /\r\nContent-Length: 500\r\n\r\n",
        ..Default::default()
    }
}
impl Transport for Mock {
    type Stream = DuplexStream;
    fn now(&self) -> Time {
        Time {
            epoch: SystemTime::UNIX_EPOCH,
            monotonic: Instant::now().into_std(),
        }
    }
    fn lifetime(&self) -> &Context {
        &self.original
    }
    fn channel(&self) -> &Context {
        &self.channel
    }
    fn admission(&self) -> Result<()> {
        check(&self.channel)?;
        check(&self.original)
    }
    fn target(&self) -> (Ipv4Addr, u16) {
        ([192, 0, 2, 6].into(), 8081)
    }
    async fn dial(&self, _: &Context) -> Result<DuplexStream> {
        assert_eq!(self.attempted.fetch_add(1, SeqCst), 0);
        let (local, mut peer) = duplex(512);
        let response = self.response;
        let channel = self.channel.clone();
        tokio::spawn(async move {
            let mut bytes = [0; 128];
            let n = peer.read(&mut bytes).await.unwrap();
            assert_eq!(
                &bytes[..n],
                b"GET / HTTP/1.1\r\nHost: 192.0.2.6:8081\r\nConnection: close\r\n\r\n"
            );
            peer.write_all(response).await.unwrap();
            channel.cancelled().await;
        });
        Ok(local)
    }
    fn begin_close(&self) {
        self.channel.cancel();
    }
    async fn close(&self, c: &Context) -> Result<Terminal> {
        self.begin_close();
        if self.delay_close {
            self.entered.cancel();
            c.cancelled().await;
            return Err(Error::DrainPending);
        }
        self.terminal.unwrap_or(Ok(Terminal::Cancelled))
    }
    async fn commit(&self, c: &Context, o: &Observation) -> Result<()> {
        assert!(self.channel.is_cancelled());
        assert_eq!(o.status, 302);
        if self.delay_accept {
            self.entered.cancel();
            self.gate.cancelled().await;
        }
        check(c)?;
        check(&self.original)?;
        self.accepted.store(true, SeqCst);
        Ok(())
    }
}
fn observer(m: &Arc<Mock>) -> Observer<Mock> {
    Observer::new(m.clone(), "/").unwrap()
}

#[tokio::test(start_paused = true)]
async fn fixed_target_consumed_only_on_admission() {
    let _guard = super::super::SLOT_TEST.lock().await;
    let m = Arc::new(normal());
    for bad in ["", "//other/", "/healthz?x", "/other"] {
        assert!(Observer::new(m.clone(), bad).is_err());
    }
    let observer = observer(&m);
    let c = Context::default();
    let cancelled = Context::default();
    cancelled.cancel();
    assert_eq!(observer.observe(&cancelled).await, Err(Error::Cancelled));
    let blocked = SLOTS.try_acquire_many(8).unwrap();
    assert_eq!(observer.observe(&c).await, Err(Error::Capacity));
    assert_eq!(m.attempted.load(SeqCst), 0);
    drop(blocked);
    assert_eq!(observer.observe(&c).await.unwrap().status, 302);
    assert!(m.accepted.load(SeqCst));
    assert!(observer.observe(&c).await.is_err());
}
#[tokio::test(start_paused = true)]
async fn rejects_unconfirmed_or_pending_teardown() {
    let _guard = super::super::SLOT_TEST.lock().await;
    for (terminal, err) in [
        (Ok(Terminal::Other), Error::HttpResponse),
        (Err(Error::DrainUncertain), Error::DrainUncertain),
    ] {
        let m = Arc::new(Mock {
            terminal: Some(terminal),
            ..normal()
        });
        assert_eq!(observer(&m).observe(&Context::default()).await, Err(err));
        assert!(!m.accepted.load(SeqCst));
    }
    let m = Arc::new(Mock {
        response: b"broken\r\n\r\n",
        ..normal()
    });
    assert_eq!(
        observer(&m).observe(&Context::default()).await,
        Err(Error::HttpResponse)
    );
    assert!(m.channel.is_cancelled());
    let failed = Arc::new(Mock {
        response: b"broken\r\n\r\n",
        terminal: Some(Err(Error::DrainUncertain)),
        ..normal()
    });
    let error = observer(&failed)
        .observe(&Context::default())
        .await
        .unwrap_err();
    assert!(error.contains(Error::HttpResponse));
    assert!(error.contains(Error::DrainUncertain));
    assert!(!failed.accepted.load(SeqCst));
    let m = Arc::new(Mock {
        delay_close: true,
        ..normal()
    });
    assert_eq!(
        observer(&m).observe(&Context::default()).await,
        Err(Error::Deadline)
    );
    assert!(m.entered.is_cancelled());
    // Join the delayed close before another scenario can consume the shared slots.
    drop(SLOTS.acquire_many(8).await.unwrap());
    assert!(!m.accepted.load(SeqCst));
}
#[tokio::test(start_paused = true)]
async fn revocation_and_blocked_acceptance_retain_capacity() {
    let _guard = super::super::SLOT_TEST.lock().await;
    for i in 0..4 {
        let deadline = Instant::now() + Duration::from_secs(1);
        let m = Arc::new(Mock {
            delay_accept: true,
            channel: if i == 2 {
                Context::until(deadline)
            } else {
                Context::default()
            },
            ..normal()
        });
        let o = observer(&m);
        let caller = if i == 1 {
            Context::until(deadline)
        } else {
            Context::default()
        };
        let (result, ()) = tokio::join!(o.observe(&caller), async {
            m.entered.cancelled().await;
            if i == 0 {
                m.original.cancel();
            }
        });
        assert_eq!(
            result,
            Err(if i == 0 {
                Error::Cancelled
            } else {
                Error::Deadline
            })
        );
        if i > 0 {
            assert_eq!(
                Instant::now(),
                if i == 3 {
                    deadline + Duration::from_secs(7)
                } else {
                    deadline
                }
            );
        }
        assert_eq!(SLOTS.available_permits(), 7);
        m.gate.cancel();
        drop(SLOTS.acquire_many(8).await.unwrap());
        assert!(!m.accepted.load(SeqCst));
    }
}
