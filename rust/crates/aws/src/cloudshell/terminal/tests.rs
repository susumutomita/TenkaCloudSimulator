//! Only synthetic TCS1 frames over a memory pair. No guest or shell.
use super::*;
mod attach;
use std::{
    sync::atomic::{AtomicBool, AtomicUsize, Ordering::SeqCst},
    time::Duration,
};
use tenka_sim_guest::session::{Codec, Frame, Kind};
use tokio::{
    io::{DuplexStream, duplex},
    time::Instant,
};
const ID: [u8; 16] = [9; 16];
const UUID: &str = "12345678-1111-4000-9000-123456789abc";
fn frame(kind: Kind, data: &[u8]) -> Frame {
    Frame {
        kind,
        session: if kind == Kind::Hello { [0; 16] } else { ID },
        payload: data.to_vec(),
    }
}
async fn pair() -> (Arc<Driver>, Codec<DuplexStream>, Context) {
    let ctx = Context::until(Instant::now() + Duration::from_secs(30));
    let (stream, other) = duplex(16384);
    let mut peer = Codec::new(other);
    peer.write(&frame(Kind::Hello, UUID.as_bytes()))
        .await
        .unwrap();
    let driver = Driver::new(&ctx, stream, UUID).await.unwrap();
    let (result, ()) = tokio::join!(driver.open(&ctx, ID, 24, 80), async {
        let request = peer.read().await.unwrap();
        assert!(request == frame(Kind::Start, &[0, 24, 0, 80]));
        peer.write(&frame(Kind::Ready, &[])).await.unwrap();
    });
    result.unwrap();
    (Arc::new(driver), peer, ctx)
}
async fn fixture() -> (Arc<Terminal>, Codec<DuplexStream>, Context) {
    let (driver, peer, ctx) = pair().await;
    (Terminal::new(&ctx, driver).unwrap(), peer, ctx)
}
fn page(t: &Arc<Terminal>, ctx: &Context) -> Channel {
    t.subscribe(ctx, |_| Ok(()), || {}).unwrap()
}

#[tokio::test(start_paused = true)]
async fn input_resize_reauthorization_and_close() {
    let (t, mut peer, ctx) = fixture().await;
    let ok = Arc::new(AtomicBool::new(true));
    let touched = Arc::new(AtomicUsize::new(0));
    let (check, touch) = (ok.clone(), touched.clone());
    let c = t
        .subscribe(
            &ctx,
            move |_| {
                if check.load(SeqCst) {
                    Ok(())
                } else {
                    Err(Error::Visit)
                }
            },
            move || {
                touch.fetch_add(1, SeqCst);
            },
        )
        .unwrap();
    c.input(b"fixture").await.unwrap();
    assert!(peer.read().await.unwrap() == frame(Kind::Input, b"fixture"));
    c.resize(40, 100).await.unwrap();
    assert!(peer.read().await.unwrap() == frame(Kind::Resize, &[0, 40, 0, 100]));
    assert_eq!(touched.load(SeqCst), 1);
    ok.store(false, SeqCst);
    assert!(c.input(b"fixture").await.is_err());
    assert!(c.resize(20, 30).await.is_err());
    peer.write(&frame(Kind::Output, b"not displayed"))
        .await
        .unwrap();
    assert!(matches!(c.next().await, Err(Error::Visit)));
    ok.store(true, SeqCst);
    peer.write(&frame(Kind::Output, b"visible")).await.unwrap();
    assert_eq!(c.next().await.unwrap().unwrap(), b"visible");
    c.close();
    c.close();
    assert_eq!(touched.load(SeqCst), 2);
    assert!(c.next().await.is_err());
    assert_eq!(t.readers(), 0);
    ctx.cancel();
}

#[tokio::test(start_paused = true)]
async fn output_survives_detach_and_eof_follows_pending_bytes() {
    let (t, mut peer, ctx) = fixture().await;
    let first = page(&t, &ctx);
    peer.write(&frame(Kind::Output, b"one\n")).await.unwrap();
    assert_eq!(first.next().await.unwrap().unwrap(), b"one\n");
    drop(first);
    assert_eq!(t.readers(), 0);
    peer.write(&frame(Kind::Output, b"two\n")).await.unwrap();
    let second = page(&t, &ctx);
    let third = page(&t, &ctx);
    for channel in [&second, &third] {
        let mut received = channel.shown();
        while received.len() < 8 {
            received.extend(channel.next().await.unwrap().unwrap());
        }
        assert_eq!(received, b"one\ntwo\n");
        assert!(channel.shown().is_empty());
    }
    assert_eq!(t.readers(), 2);
    peer.write(&frame(Kind::Output, b"last")).await.unwrap();
    peer.write(&frame(Kind::Exit, &[0; 4])).await.unwrap();
    for channel in [&second, &third] {
        assert_eq!(channel.next().await.unwrap().unwrap(), b"last");
        assert!(channel.next().await.unwrap().is_none());
    }
    assert!(t.ended());
}

#[tokio::test(start_paused = true)]
async fn late_page_sees_whole_lines_while_live_reader_loses_no_bytes() {
    let (t, mut peer, ctx) = fixture().await;
    let live = page(&t, &ctx);
    let slow = page(&t, &ctx);
    let line = format!("{}\n", "日本語".repeat(110));
    let bytes = line.repeat(2 * SCROLLBACK / line.len());
    let ((), out, ()) = tokio::join!(
        async {
            for part in bytes.as_bytes().chunks(MAX_PAYLOAD) {
                peer.write(&frame(Kind::Output, part)).await.unwrap();
            }
        },
        async {
            let mut received = Vec::new();
            while received.len() < bytes.len() {
                let chunk = live.next().await.unwrap().unwrap();
                assert!(chunk.len() <= MAX_PAYLOAD);
                received.extend(chunk);
            }
            received
        },
        async {
            let mut changed = t.changed.subscribe();
            while !t.state.lock().unwrap().behind() {
                changed.changed().await.unwrap();
            }
            assert!(slow.shown().len() > SCROLLBACK / 2);
            slow.close();
        }
    );
    assert_eq!(out, bytes.as_bytes());
    let late = page(&t, &ctx);
    let shown = late.shown();
    assert!(shown.len() <= SCROLLBACK && shown.len() >= SCROLLBACK - line.len());
    assert!(shown.starts_with(line.as_bytes()) && bytes.as_bytes().ends_with(&shown));
    assert!(late.shown().is_empty());
    ctx.cancel();
}

#[tokio::test(start_paused = true)]
async fn close_and_cancellation_wake_waiters() {
    let (t, _peer, ctx) = fixture().await;
    let c = page(&t, &ctx);
    let (r, ()) = tokio::join!(c.next(), async {
        tokio::task::yield_now().await;
        c.close();
    });
    assert!(r.is_err());
    let page_ctx = Context::default();
    let second = page(&t, &page_ctx);
    let (r, ()) = tokio::join!(second.next(), async {
        tokio::task::yield_now().await;
        page_ctx.cancel();
    });
    assert!(r.is_err());
    assert!(second.input(b"fixture").await.is_err());
    assert!(!t.ended());
    ctx.cancel();
}

#[tokio::test(start_paused = true)]
async fn attaching_during_output_preserves_every_live_byte() {
    let (t, mut peer, ctx) = fixture().await;
    let live = page(&t, &ctx);
    let line = b"fixture\n";
    let writer = async {
        for _ in 0..600 {
            peer.write(&frame(Kind::Output, line)).await.unwrap();
            tokio::task::yield_now().await;
        }
        peer.write(&frame(Kind::Exit, &[0; 4])).await.unwrap();
    };
    let reader = async {
        let mut output = Vec::new();
        while let Some(bytes) = live.next().await.unwrap() {
            output.extend(bytes);
        }
        assert_eq!(output, line.repeat(600));
    };
    let reattaching = async {
        for _ in 0..200 {
            let reader = page(&t, &ctx);
            let snapshot = reader.shown();
            assert!(snapshot.chunks(line.len()).all(|part| part == line));
            tokio::task::yield_now().await;
            reader.close();
        }
    };
    tokio::join!(writer, reader, reattaching);
    assert_eq!(t.readers(), 1);
}
