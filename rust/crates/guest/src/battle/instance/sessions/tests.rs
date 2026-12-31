use super::*;
use crate::session::{Codec, Frame, Kind};
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering::SeqCst};
use tokio::io::{DuplexStream, duplex};

const UUID: &str = "a1234567-b123-c123-d123-0123456789ab";
fn bounded() -> Context {
    Context::until(Instant::now() + Duration::from_secs(60))
}
struct Memory {
    entry: Arc<Entry>,
    mode: &'static str,
    calls: AtomicUsize,
    drift: AtomicBool,
    entered: Context,
    release: Context,
}

impl Provider for Memory {
    type Stream = MemoryStream;
    fn configured(&self) -> bool {
        true
    }
    fn retained(&self, region: &str, id: &str) -> Option<Arc<Entry>> {
        (region == "r" && id == "i").then(|| self.entry.clone())
    }
    fn current(&self, e: &Arc<Entry>) -> bool {
        Arc::ptr_eq(e, &self.entry) && !e.resource_closed.is_cancelled()
    }
    fn ready(&self, _: &Context, e: &Entry) -> bool {
        !self.drift.load(SeqCst) && e.canonical == "exact-plan"
    }
    async fn dial(&self, _: &Context, e: &Entry) -> Dial<Self::Stream> {
        self.calls.fetch_add(1, SeqCst);
        assert_eq!(e.session_socket, "private-session");
        self.entered.cancel();
        match self.mode {
            "deferred" => {
                self.release.cancelled().await;
                return (None, Some(anyhow::anyhow!("uncertain dial")));
            }
            "fail" => return (None, Some(anyhow::anyhow!("unavailable"))),
            "late-drift" => self.drift.store(true, SeqCst),
            _ => {}
        }
        let (host, guest) = duplex(256);
        let mode = self.mode;
        tokio::spawn(async move {
            let mut codec = Codec::new(guest);
            let id = if mode == "wrong" {
                "11111111-1111-4111-8111-111111111111"
            } else {
                UUID
            };
            codec
                .write(&Frame {
                    kind: Kind::Hello,
                    session: [0; 16],
                    payload: id.as_bytes().to_vec(),
                })
                .await
                .unwrap();
            let Ok(frame) = codec.read().await else {
                return;
            };
            assert_eq!(frame.kind, Kind::Start);
            let session = frame.session;
            codec
                .write(&Frame {
                    kind: Kind::Ready,
                    session,
                    payload: vec![],
                })
                .await
                .unwrap();
            if let Ok(close) = codec.read().await {
                assert_eq!(close.kind, Kind::Close);
                codec
                    .write(&Frame {
                        kind: Kind::Exit,
                        session,
                        payload: vec![0; 4],
                    })
                    .await
                    .unwrap();
            }
        });
        let mut stream = MemoryStream {
            stream: host,
            blocked: None,
            revoke: None,
        };
        if self.mode == "blocked-close" {
            let wait = self.release.clone();
            stream.blocked = Some(Box::pin(async move {
                wait.cancelled().await;
            }));
        }
        (Some(stream), None)
    }
}

fn fixture(mode: &'static str) -> (Arc<Memory>, Arc<Backend<Memory>>, Target, Context) {
    let target = Target {
        region: "r".into(),
        stack_id: "s".into(),
        instance_id: "i".into(),
    };
    let provider = Arc::new(Memory {
        entry: Arc::new(Entry {
            target: target.clone(),
            session_socket: "private-session".into(),
            uuid: UUID.into(),
            image_sha256: "a".repeat(64),
            canonical: "exact-plan".into(),
            shell: false,
            lifetime: bounded(),
            resource_closed: Context::default(),
        }),
        mode,
        calls: AtomicUsize::new(0),
        drift: false.into(),
        entered: Context::default(),
        release: Context::default(),
    });
    let slot = Slot::default();
    let backend = slot.get(provider.clone(), "a".repeat(64)).unwrap();
    assert!(Arc::ptr_eq(
        &backend,
        &slot.get(provider.clone(), "a".repeat(64)).unwrap()
    ));
    let ctx = bounded();
    assert_eq!(backend.resolve(&ctx, "r", "i").unwrap(), target);
    (provider, backend, target, ctx)
}

#[tokio::test(start_paused = true)]
async fn hello_and_owner_invalidation() {
    let (p, b, t, c) = fixture("ok");
    let d = b.open(&c, &t).await.unwrap();
    assert!(b.open(&c, &t).await.is_err());
    assert_eq!(p.calls.load(SeqCst), 1);
    p.entry.resource_closed.cancel();
    d.wait_cleanup(&c).await.unwrap();
    assert!(b.resolve(&c, "r", "i").is_err());
    b.wait_cleanup(&c).await.unwrap();
}

#[tokio::test(start_paused = true)]
async fn reject_drift_wrong_greeting_and_retry_after_join() {
    for mode in ["wrong", "fail", "target", "database", "late-drift"] {
        let (p, b, mut t, c) = fixture(mode);
        if mode == "database" {
            p.drift.store(true, SeqCst);
        }
        if mode == "target" {
            t.stack_id = "foreign".into();
        }
        assert!(b.open(&c, &t).await.is_err());
        assert_eq!(
            p.calls.load(SeqCst),
            usize::from(!matches!(mode, "database" | "target"))
        );
        if matches!(mode, "wrong" | "fail") {
            assert!(b.open(&c, &t).await.is_err());
            assert_eq!(p.calls.load(SeqCst), 2);
        }
        assert_eq!(b.wait_cleanup(&c).await.is_err(), mode == "fail");
    }
}

#[tokio::test(start_paused = true)]
async fn one_channel_with_fresh_hello_and_notice_after_unconfirmed_end() {
    let (p, b, t, c) = fixture("ok");
    for n in 1..=9 {
        let d = b.open(&c, &t).await.unwrap();
        d.open(&c, [n; 16], 24, 80).await.unwrap();
        d.terminate(&c).await.unwrap();
        d.wait_cleanup(&c).await.unwrap();
        assert!(d.exit_acknowledged());
    }
    let d = b.open(&c, &t).await.unwrap();
    d.open(&c, [10; 16], 24, 80).await.unwrap();
    assert!(b.open(&c, &t).await.is_err());
    d.close().await.unwrap();
    assert!(!d.exit_acknowledged());
    let end = Instant::now();
    let next = b.open(&c, &t).await.unwrap();
    assert!(end.elapsed() >= NOTICE);
    assert_eq!(p.calls.load(SeqCst), 11);
    next.close().await.unwrap();
    assert_eq!(b.state.lock().unwrap().attempts.len(), 1);
    b.wait_cleanup(&c).await.unwrap();
    b.forget(&c, &p.entry).await.unwrap();
    assert!(b.state.lock().unwrap().attempts.is_empty());
}

#[tokio::test(start_paused = true)]
async fn shutdown_fences_deferred_dial_even_when_caller_drops() {
    let (p, b, t, c) = fixture("deferred");
    let task = tokio::spawn({
        let b = b.clone();
        let t = t.clone();
        let c = c.clone();
        async move { b.open(&c, &t).await }
    });
    p.entered.cancelled().await;
    task.abort();
    assert!(task.await.is_err());
    assert!(
        b.wait_cleanup(&Context::until(Instant::now() + Duration::from_millis(10)))
            .await
            .is_err()
    );
    assert!(b.open(&c, &t).await.is_err());
    p.release.cancel();
    assert!(b.wait_cleanup(&c).await.is_err());
    assert_eq!(p.calls.load(SeqCst), 1);
}

#[tokio::test(start_paused = true)]
async fn blocked_close_then_failure_stays_with_attempt() {
    let (provider, backend, target, ctx) = fixture("blocked-close");
    let driver = backend.open(&ctx, &target).await.unwrap();
    driver.revoke();
    let wait = Context::until(Instant::now() + Duration::from_millis(10));
    let failure = backend.wait_cleanup(&wait).await.unwrap_err().to_string();
    assert!(failure.contains("deadline exceeded"), "{failure}");
    provider.release.cancel();
    for _ in 0..2 {
        let failure = backend.wait_cleanup(&ctx).await.unwrap_err().to_string();
        assert!(failure.contains("synthetic close failure"), "{failure}");
    }
    assert!(backend.forget(&ctx, &provider.entry).await.is_err());
}

#[tokio::test(start_paused = true)]
async fn mid_read_revocation_discards_output() {
    use tokio::io::AsyncReadExt;
    let (p, _, _, ctx) = fixture("ok");
    let (stream, mut remote) = duplex(32);
    remote.write_all(b"sample").await.unwrap();
    let raw = MemoryStream {
        stream,
        blocked: None,
        revoke: Some(p.entry.resource_closed.clone()),
    };
    let mut checked = Channel::new(raw, p.clone(), p.entry.clone(), ctx);
    let mut data = [99; 8];
    assert!(checked.read(&mut data).await.is_err());
    assert_eq!(&data[..6], &[0; 6]);
    assert_eq!(&data[6..], &[99; 2]);
}

use std::{
    io,
    pin::Pin,
    task::{Context as Task, Poll},
};
struct MemoryStream {
    stream: DuplexStream,
    blocked: Option<Pin<Box<dyn Future<Output = ()> + Send>>>,
    revoke: Option<Context>,
}
impl AsyncRead for MemoryStream {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Task<'_>,
        dst: &mut tokio::io::ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        let result = Pin::new(&mut self.stream).poll_read(cx, dst);
        if let Some(cancel) = self.revoke.take() {
            cancel.cancel();
        }
        result
    }
}
impl AsyncWrite for MemoryStream {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Task<'_>,
        data: &[u8],
    ) -> Poll<io::Result<usize>> {
        Pin::new(&mut self.stream).poll_write(cx, data)
    }
    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Task<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_flush(cx)
    }
    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Task<'_>) -> Poll<io::Result<()>> {
        if let Some(wait) = self.blocked.as_mut() {
            std::task::ready!(wait.as_mut().poll(cx));
            return Poll::Ready(Err(io::Error::other("synthetic close failure")));
        }
        Pin::new(&mut self.stream).poll_shutdown(cx)
    }
}

#[tokio::test(start_paused = true)]
async fn expiry_at_driver_construction_returns_stream_for_confirmed_close() {
    let (p, _, _, ctx) = fixture("ok");
    let (stream, mut remote) = duplex(32);
    let raw = MemoryStream {
        stream,
        blocked: None,
        revoke: None,
    };
    let conn = Channel::new(raw, p.clone(), p.entry.clone(), ctx.clone());
    let closure = conn.closed.clone();
    // Dial and initial deadline validation have succeeded. Time expires
    // precisely before the driver's own constructor admission.
    assert!(!ctx.is_cancelled());
    tokio::time::advance(Duration::from_secs(61)).await;
    let err = conn.handshake(&ctx, UUID).await.err().unwrap();
    assert!(matches!(err.error, session::Error::Lifetime));
    assert!(err.driver.is_none());
    assert!(closure.closed_at().is_some());
    use tokio::io::AsyncReadExt;
    assert_eq!(remote.read(&mut [0; 1]).await.unwrap(), 0);
}

#[tokio::test(start_paused = true)]
async fn constructor_errors_preserve_protocol_and_duration_reasons() {
    for (uuid, protocol) in [("bad-uuid", true), (UUID, false)] {
        let (p, _, _, _) = fixture("ok");
        let ctx = Context::until(Instant::now() + session::MAX_LIFETIME + Duration::from_secs(30));
        let (stream, _) = duplex(32);
        let conn = Channel::new(
            MemoryStream {
                stream,
                blocked: None,
                revoke: None,
            },
            p.clone(),
            p.entry.clone(),
            ctx.clone(),
        );
        let closure = conn.closed.clone();
        let err = conn.handshake(&ctx, uuid).await.err().unwrap();
        assert!(matches!(
            (protocol, err.error),
            (true, session::Error::Protocol) | (false, session::Error::Lifetime)
        ));
        assert!(closure.closed_at().is_some());
    }
}
