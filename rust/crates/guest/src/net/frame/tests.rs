use super::*;
use std::{
    pin::Pin,
    task::{Context, Poll},
};
use tokio::io::AsyncWriteExt;

fn wire(frame: &[u8]) -> Vec<u8> {
    let mut b = (frame.len() as u32).to_be_bytes().to_vec();
    b.extend(frame);
    b
}
#[tokio::test]
async fn wire_and_fragmentation() {
    for n in [14, 42, 60, 1500, 1514] {
        let frame = vec![0xa5; n];
        let mut b = Vec::new();
        Encoder::new(&mut b).write_frame(&frame).await.unwrap();
        assert_eq!(b, wire(&frame));
        assert_eq!(Decoder::new(&b[..]).read_frame().await.unwrap(), frame);
        let (mut tx, rx) = tokio::io::duplex(1);
        let send = tokio::spawn(async move { tx.write_all(&b).await.unwrap() });
        assert_eq!(Decoder::new(rx).read_frame().await.unwrap(), frame);
        send.await.unwrap();
    }
}
#[tokio::test]
async fn no_resync_after_invalid_length_or_truncation() {
    for size in [0, 1, 13, 1515, 65536, u32::MAX] {
        let mut b = size.to_be_bytes().to_vec();
        b.extend(wire(&[0; 14]));
        let mut source = &b[..];
        let mut d = Decoder::new(&mut source);
        assert!(matches!(d.read_frame().await, Err(Error::Size)));
        assert!(matches!(d.read_frame().await, Err(Error::Failed)));
        assert_eq!(source.len(), 18);
    }
    let b = wire(&[0; 14]);
    for n in 0..b.len() {
        let mut d = Decoder::new(&b[..n]);
        assert!(matches!(d.read_frame().await, Err(Error::Io(_))));
        assert!(matches!(d.read_frame().await, Err(Error::Failed)));
    }
}
#[derive(Default)]
struct Broken {
    calls: usize,
    n: Option<usize>,
}
impl AsyncWrite for Broken {
    fn poll_write(
        mut self: Pin<&mut Self>,
        _: &mut Context<'_>,
        _: &[u8],
    ) -> Poll<io::Result<usize>> {
        self.calls += 1;
        Poll::Ready(self.n.ok_or_else(|| io::Error::other("closed")))
    }
    fn poll_flush(self: Pin<&mut Self>, _: &mut Context<'_>) -> Poll<io::Result<()>> {
        Poll::Ready(Ok(()))
    }
    fn poll_shutdown(self: Pin<&mut Self>, _: &mut Context<'_>) -> Poll<io::Result<()>> {
        Poll::Ready(Ok(()))
    }
}
#[tokio::test]
async fn uncertain_writes_never_retried() {
    for n in [None, Some(0), Some(3), Some(17), Some(19)] {
        let mut w = Broken {
            n,
            ..Default::default()
        };
        let mut e = Encoder::new(&mut w);
        assert!(matches!(e.write_frame(&[0; 14]).await, Err(Error::Io(_))));
        assert!(matches!(e.write_frame(&[0; 14]).await, Err(Error::Failed)));
        assert_eq!(w.calls, 1);
    }
    let mut b = vec![];
    let mut e = Encoder::new(&mut b);
    for n in [0, 13, 1515] {
        assert!(matches!(e.write_frame(&vec![0; n]).await, Err(Error::Size)));
    }
    e.write_frame(&[1; 14]).await.unwrap();
    assert_eq!(b, wire(&[1; 14]));
}
#[tokio::test(start_paused = true)]
async fn cancellation_poison_is_permanent() {
    let (a, b) = tokio::io::duplex(1);
    let mut d = Decoder::new(a);
    let mut e = Encoder::new(b);
    let delay = std::time::Duration::from_secs(1);
    assert!(tokio::time::timeout(delay, d.read_frame()).await.is_err());
    assert!(matches!(d.read_frame().await, Err(Error::Failed)));
    assert!(matches!(e.write_frame(&[0; 14]).await, Err(Error::Io(_))));
    assert!(matches!(e.write_frame(&[0; 14]).await, Err(Error::Failed)));
    let (mut a, b) = tokio::io::duplex(1);
    a.write_all(&[0]).await.unwrap();
    let mut blocked = Encoder::new(a);
    assert!(
        tokio::time::timeout(delay, blocked.write_frame(&[0; 14]))
            .await
            .is_err()
    );
    drop(b);
    assert!(matches!(
        blocked.write_frame(&[0; 14]).await,
        Err(Error::Failed)
    ));
}
#[tokio::test]
async fn concurrent_whole_records() {
    let encoder = std::sync::Arc::new(tokio::sync::Mutex::new(Encoder::new(Vec::<u8>::new())));
    let mut tasks = tokio::task::JoinSet::new();
    for i in 0..64 {
        let shared = encoder.clone();
        tasks.spawn(async move { shared.lock().await.write_frame(&[i; 60]).await.unwrap() });
    }
    tasks.join_all().await;
    let stream = &encoder.lock().await.destination;
    let mut decoder = Decoder::new(&stream[..]);
    let mut seen = [false; 64];
    for _ in 0..64 {
        let frame = decoder.read_frame().await.unwrap();
        assert_eq!(frame, [frame[0]; 60]);
        assert!(!std::mem::replace(&mut seen[frame[0] as usize], true));
    }
}
