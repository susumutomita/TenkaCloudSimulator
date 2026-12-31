use super::*;
use tokio::io::{DuplexStream, duplex};

const ID: Id = [0xab; 16];
const UUID: &str = "a1234567-b123-c123-d123-0123456789ab";

fn frame(kind: Kind, payload: &[u8]) -> Frame {
    Frame {
        kind,
        session: if kind == Kind::Hello { [0; 16] } else { ID },
        payload: payload.to_vec(),
    }
}

fn limit(seconds: u64) -> Context {
    Context::until(Instant::now() + Duration::from_secs(seconds))
}

async fn pair() -> (Driver, Codec<DuplexStream>, Context) {
    let (stream, remote) = duplex(128);
    let mut peer = Codec::new(remote);
    peer.write(&frame(Kind::Hello, UUID.as_bytes()))
        .await
        .unwrap();
    let lifetime = limit(60);
    let d = Driver::new(&lifetime, stream, UUID).await.unwrap();
    (d, peer, lifetime)
}

async fn start(d: &Driver, peer: &mut Codec<DuplexStream>) {
    let ctx = limit(1);
    let (result, ()) = tokio::join!(d.open(&ctx, ID, 24, 80), async {
        assert!(peer.read().await.unwrap() == frame(Kind::Start, &[0, 24, 0, 80]));
        peer.write(&frame(Kind::Ready, &[])).await.unwrap();
    });
    result.unwrap();
    assert!(d.active());
}

#[tokio::test]
async fn wire_format_and_sequence_bounds() {
    let mut writer = Codec::new(Vec::<u8>::new());
    let ready = frame(Kind::Ready, &[]);
    writer.write(&ready).await.unwrap();
    let mut wire = b"TCS1\x03\0\0\0".to_vec();
    wire.extend(1u64.to_be_bytes());
    wire.extend(ID);
    wire.extend([0; 4]);
    assert_eq!(writer.stream, wire);
    for index in [0, 4, 5, 6, 7, 15, 32] {
        let mut bad = wire.clone();
        bad[index] = 255;
        assert!(matches!(
            Codec::new(bad.as_slice()).read().await,
            Err(Error::Protocol)
        ));
    }
    let mut reader = Codec::new(wire.as_slice());
    assert!(reader.read().await.unwrap() == ready);
    for received in [1, u64::MAX] {
        reader.stream = wire.as_slice();
        reader.received = received;
        assert!(matches!(reader.read().await, Err(Error::Protocol)));
    }
    writer.sent = u64::MAX;
    assert!(matches!(writer.write(&ready).await, Err(Error::Protocol)));
    assert_eq!(wire, writer.stream);
}

#[tokio::test]
async fn validate_before_write() {
    let mut w = Codec::new(Vec::<u8>::new());
    for f in [
        frame(Kind::Hello, UUID.to_uppercase().as_bytes()),
        Frame {
            session: ID,
            ..frame(Kind::Hello, UUID.as_bytes())
        },
        Frame {
            session: [0; 16],
            ..frame(Kind::Close, &[])
        },
        frame(Kind::Start, &[0, 0, 0, 1]),
        frame(Kind::Resize, &[1, 45, 0, 1]),
        frame(Kind::Ready, b"x"),
        frame(Kind::Close, b"x"),
        frame(Kind::Input, &[]),
        frame(Kind::Output, &vec![1; MAX_PAYLOAD + 1]),
        frame(Kind::Exit, &[0; 3]),
        frame(Kind::Failure, b"unknown"),
    ] {
        assert!(matches!(w.write(&f).await, Err(Error::Protocol)));
    }
    assert!(w.stream.is_empty());
    assert_eq!(w.sent, 0);
    assert!(size(1, 501).is_err());
    assert_eq!(size(300, 500).unwrap(), [1, 44, 1, 244]);
    let max = frame(Kind::Input, &vec![1; MAX_PAYLOAD]);
    w.write(&max).await.unwrap();
    assert!(Codec::new(w.stream.as_slice()).read().await.unwrap() == max);
}

#[tokio::test(start_paused = true)]
async fn bound_and_hello_before_start() {
    for ctx in [
        Context::default(),
        limit(0),
        limit(MAX_LIFETIME.as_secs() + 1),
    ] {
        let error = Driver::new(&ctx, duplex(128).0, UUID).await.err().unwrap();
        assert!(matches!(error.error, Error::Lifetime));
        assert!(error.driver.is_none());
    }
    for silent in [false, true] {
        let (stream, other) = duplex(128);
        let mut peer = Codec::new(other);
        if !silent {
            peer.write(&frame(Kind::Hello, b"01234567-b123-c123-d123-0123456789ab"))
                .await
                .unwrap();
        }
        let err = Driver::new(&limit(60), stream, UUID).await.err().unwrap();
        assert!(matches!(
            (silent, err.error),
            (true, Error::Deadline) | (false, Error::Protocol)
        ));
        let failed = err.driver.unwrap();
        failed.wait_cleanup(&limit(1)).await.unwrap();
        assert!(!failed.exit_acknowledged());
        assert!(peer.read().await.is_err());
    }
}

#[tokio::test(start_paused = true)]
async fn resume_and_drain_after_exit() {
    let (d, mut peer, ctx) = pair().await;
    assert!(d.open(&ctx, [0; 16], 1, 1).await.is_err());
    assert!(d.open(&ctx, ID, 0, 1).await.is_err());
    assert!(d.input(&[1]).await.is_err());
    assert!(d.resize(1, 1).await.is_err());
    start(&d, &mut peer).await;
    assert!(d.open(&ctx, ID, 1, 1).await.is_err());
    assert!(matches!(d.next(&limit(1)).await, Err(Error::Deadline)));
    assert!(d.active());
    d.input(&[0, 1, 2]).await.unwrap();
    assert!(peer.read().await.unwrap() == frame(Kind::Input, &[0, 1, 2]));
    d.resize(30, 90).await.unwrap();
    assert!(peer.read().await.unwrap() == frame(Kind::Resize, &[0, 30, 0, 90]));
    peer.write(&frame(Kind::Output, &[1])).await.unwrap();
    let cancelled = Context::default();
    cancelled.cancel();
    assert!(matches!(d.next(&cancelled).await, Err(Error::Cancelled)));
    assert_eq!(d.next(&ctx).await.unwrap(), Some(vec![1]));
    peer.write(&frame(Kind::Output, &[2])).await.unwrap();
    peer.write(&frame(Kind::Exit, &[0; 4])).await.unwrap();
    d.wait_cleanup(&ctx).await.unwrap();
    assert!(d.exit_acknowledged());
    assert!(!d.active());
    assert_eq!(d.next(&ctx).await.unwrap(), Some(vec![2]));
    assert_eq!(d.next(&ctx).await.unwrap(), None);
    d.terminate(&ctx).await.unwrap();
    d.close().await.unwrap();
    assert!(d.exit_acknowledged());
}

#[tokio::test(start_paused = true)]
async fn require_ready_for_bound_session() {
    for reply in [
        frame(Kind::Output, &[1]),
        Frame {
            session: [2; 16],
            ..frame(Kind::Ready, &[])
        },
    ] {
        let (d, mut peer, ctx) = pair().await;
        peer.write(&reply).await.unwrap();
        assert!(matches!(d.open(&ctx, ID, 1, 1).await, Err(Error::Protocol)));
        d.wait_cleanup(&ctx).await.unwrap();
        assert!(!d.active());
    }
}

#[tokio::test(start_paused = true)]
async fn failures_withhold_buffered_output() {
    for reply in [
        Some(frame(Kind::Ready, &[])),
        Some(frame(Kind::Failure, b"overflow")),
        Some(Frame {
            session: [1; 16],
            ..frame(Kind::Exit, &[0; 4])
        }),
        None,
    ] {
        let (d, mut peer, ctx) = pair().await;
        start(&d, &mut peer).await;
        peer.write(&frame(Kind::Output, &[1])).await.unwrap();
        if let Some(f) = &reply {
            peer.write(f).await.unwrap();
        }
        drop(peer);
        d.wait_cleanup(&ctx).await.unwrap();
        let failure = d.next(&ctx).await.unwrap_err();
        match reply.map(|f| f.kind) {
            Some(Kind::Failure) => assert!(matches!(failure, Error::Unavailable)),
            Some(_) => assert!(matches!(failure, Error::Protocol)),
            None => assert!(matches!(failure, Error::Io(_))),
        }
        assert!(!d.exit_acknowledged());
    }
}

#[tokio::test(start_paused = true)]
async fn terminate_releases_backpressure_and_waits_for_exit() {
    let (d, mut peer, ctx) = pair().await;
    start(&d, &mut peer).await;
    let guest = tokio::spawn(async move {
        for i in 0..100 {
            peer.write(&frame(Kind::Output, &[i])).await.unwrap();
        }
        assert!(peer.read().await.unwrap() == frame(Kind::Close, &[]));
        peer.write(&frame(Kind::Exit, &[0; 4])).await.unwrap();
    });
    tokio::time::sleep(Duration::from_millis(10)).await;
    assert_eq!(d.output.lock().await.len(), 32);
    assert!(!guest.is_finished());
    d.terminate(&ctx).await.unwrap();
    guest.await.unwrap();
    assert!(d.exit_acknowledged());
}

#[tokio::test(start_paused = true)]
async fn interrupted_transitions_are_terminal() {
    let (d, _peer, _ctx) = pair().await;
    assert!(matches!(
        d.open(&limit(1), ID, 1, 1).await,
        Err(Error::Deadline)
    ));
    d.wait_cleanup(&limit(1)).await.unwrap();
    assert!(!d.active());
    let (d, mut peer, _ctx) = pair().await;
    start(&d, &mut peer).await;
    assert!(matches!(d.terminate(&limit(1)).await, Err(Error::Deadline)));
    assert!(peer.read().await.unwrap() == frame(Kind::Close, &[]));
    assert!(!d.exit_acknowledged());
    d.wait_cleanup(&limit(1)).await.unwrap();
}

#[tokio::test(start_paused = true)]
async fn revocation_and_expiry_stop_delivery() {
    for how in 0..3 {
        let (d, mut peer, ctx) = pair().await;
        start(&d, &mut peer).await;
        peer.write(&frame(Kind::Output, &[2])).await.unwrap();
        match how {
            0 => d.revoke(),
            1 => ctx.cancel(),
            _ => tokio::time::advance(Duration::from_secs(60)).await,
        }
        assert!(!d.active());
        assert!(d.input(&[1]).await.is_err());
        assert!(d.next(&limit(1)).await.is_err());
        d.wait_cleanup(&limit(1)).await.unwrap();
        assert!(!d.exit_acknowledged());
        assert!(peer.read().await.is_err());
    }
}

#[tokio::test(start_paused = true)]
async fn blocked_write_is_bounded() {
    let (d, mut peer, ctx) = pair().await;
    start(&d, &mut peer).await;
    assert!(matches!(d.input(&[1; 512]).await, Err(Error::Deadline)));
    d.wait_cleanup(&ctx).await.unwrap();
    assert!(!d.active());
}

use std::{
    io,
    pin::Pin,
    task::{Context as TaskContext, Poll},
};
use tokio::io::ReadBuf;

struct GatedClose(DuplexStream, oneshot::Receiver<()>);
impl AsyncRead for GatedClose {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut TaskContext<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        Pin::new(&mut self.0).poll_read(cx, buf)
    }
}
impl AsyncWrite for GatedClose {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut TaskContext<'_>,
        buf: &[u8],
    ) -> Poll<io::Result<usize>> {
        Pin::new(&mut self.0).poll_write(cx, buf)
    }
    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut TaskContext<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.0).poll_flush(cx)
    }
    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut TaskContext<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.1)
            .poll(cx)
            .map(|_| Err(io::Error::other("close failed")))
    }
}

#[tokio::test(start_paused = true)]
async fn close_timeout_leaves_receipt_and_preserves_late_error() {
    let (stream, other) = duplex(128);
    let mut peer = Codec::new(other);
    peer.write(&frame(Kind::Hello, UUID.as_bytes()))
        .await
        .unwrap();
    let (release, gate) = oneshot::channel();
    let ctx = limit(60);
    let d = Driver::new(&ctx, GatedClose(stream, gate), UUID)
        .await
        .unwrap();
    start(&d, &mut peer).await;
    assert!(matches!(d.close().await, Err(Error::CloseUnconfirmed(_))));
    assert!(!d.active());
    assert!(!d.exit_acknowledged());
    release.send(()).unwrap();
    for _ in 0..2 {
        assert_eq!(
            d.wait_cleanup(&ctx).await.unwrap_err().to_string(),
            "close failed"
        );
    }
}
