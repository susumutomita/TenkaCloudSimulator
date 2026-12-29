//! Single-owner transport shared by the two native QEMU control protocols.
//! A protocol fault or a dropped RPC may retire the channel before close is
//! called. Retain the first shutdown result for every later observer.
use std::{io, sync::Arc, time::Duration};
use tokio::{
    io::{AsyncRead, AsyncWrite, AsyncWriteExt, BufReader},
    sync::watch,
    time::{Instant, timeout, timeout_at},
};

pub(super) trait Stream: AsyncRead + AsyncWrite + Unpin + Send {}
impl<T: AsyncRead + AsyncWrite + Unpin + Send> Stream for T {}
pub(super) type Reader = BufReader<Box<dyn Stream>>;

#[derive(Clone)]
pub(super) struct Shutdown {
    timeout: Duration,
    outcome: watch::Sender<Option<Result<(), Arc<io::Error>>>>,
}

impl Shutdown {
    fn retain(&self, result: io::Result<()>) {
        self.outcome.send_if_modified(|slot| {
            if slot.is_some() {
                return false;
            }
            *slot = Some(result.map_err(Arc::new));
            true
        });
    }

    /// Include the time taken to interrupt a pending RPC. Concurrent close
    /// callers and the shutdown task share the same immutable receipt.
    pub(super) async fn finish(&self, retire: impl Future<Output = ()>) -> io::Result<()> {
        let mut rx = self.outcome.subscribe();
        let wait = async {
            retire.await;
            let _ = rx.wait_for(Option::is_some).await;
        };
        if timeout(self.timeout, wait).await.is_err() {
            self.retain(Err(io::ErrorKind::TimedOut.into()));
        }
        match self.outcome.borrow().as_ref().expect("shutdown receipt") {
            Ok(()) => Ok(()),
            Err(error) => Err(match error.raw_os_error() {
                Some(code) => io::Error::from_raw_os_error(code),
                None => io::Error::new(error.kind(), error.clone()),
            }),
        }
    }
}

pub(super) struct Channel {
    reader: Option<Reader>,
    shutdown: Shutdown,
}

impl Channel {
    pub(super) fn new(stream: impl Stream + 'static, timeout: Duration) -> (Self, Shutdown) {
        let shutdown = Shutdown {
            timeout,
            outcome: watch::channel(None).0,
        };
        let reader: Reader = BufReader::with_capacity(4096, Box::new(stream));
        (
            Self {
                reader: Some(reader),
                shutdown: shutdown.clone(),
            },
            shutdown,
        )
    }

    pub(super) fn reader(&mut self) -> &mut Reader {
        self.reader.as_mut().expect("only taken in Drop")
    }
}

impl Drop for Channel {
    fn drop(&mut self) {
        let Some(mut reader) = self.reader.take() else {
            return;
        };
        let Ok(runtime) = tokio::runtime::Handle::try_current() else {
            self.shutdown.retain(Err(io::ErrorKind::Interrupted.into()));
            return;
        };
        // No background task owns a usable channel. Its only operation is
        // shutdown, bounded even if every caller has abandoned observation.
        let shutdown = self.shutdown.clone();
        let deadline = Instant::now() + shutdown.timeout;
        runtime.spawn(async move {
            let result = timeout_at(deadline, reader.get_mut().shutdown())
                .await
                .unwrap_or_else(|_| Err(io::ErrorKind::TimedOut.into()));
            drop(reader);
            shutdown.retain(result);
        });
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{qga, qmp};
    use std::{
        pin::Pin,
        sync::atomic::{AtomicUsize, Ordering},
        task::{Context, Poll},
    };
    use tokio::io::ReadBuf;

    // A finite response script with a faulty shutdown. No transport endpoints.
    struct Fault {
        replies: &'static [u8],
        stall: bool,
        drops: Arc<AtomicUsize>,
    }

    impl Drop for Fault {
        fn drop(&mut self) {
            self.drops.fetch_add(1, Ordering::SeqCst);
        }
    }

    impl AsyncRead for Fault {
        fn poll_read(
            mut self: Pin<&mut Self>,
            cx: &mut Context<'_>,
            buf: &mut ReadBuf<'_>,
        ) -> Poll<io::Result<()>> {
            Pin::new(&mut self.replies).poll_read(cx, buf)
        }
    }

    impl AsyncWrite for Fault {
        fn poll_write(
            self: Pin<&mut Self>,
            _: &mut Context<'_>,
            bytes: &[u8],
        ) -> Poll<io::Result<usize>> {
            Poll::Ready(Ok(bytes.len()))
        }
        fn poll_flush(self: Pin<&mut Self>, _: &mut Context<'_>) -> Poll<io::Result<()>> {
            Poll::Ready(Ok(()))
        }
        fn poll_shutdown(self: Pin<&mut Self>, _: &mut Context<'_>) -> Poll<io::Result<()>> {
            if self.stall {
                Poll::Pending
            } else {
                Poll::Ready(Err(io::Error::other("peer shutdown failed")))
            }
        }
    }

    #[tokio::test(start_paused = true)]
    async fn guest_agent_retains_shutdown_errors_and_limits_stalls() {
        for stall in [false, true] {
            let drops = Arc::new(AtomicUsize::new(0));
            let stream = Fault {
                replies: b"\xff{\"id\":1,\"return\":0}\n",
                stall,
                drops: drops.clone(),
            };
            let client = qga::Client::new(
                &qga::Context::default(),
                stream,
                qga::Options::default(),
                |nonce| {
                    nonce.fill(0);
                    Ok(())
                },
            )
            .await
            .unwrap();
            let start = Instant::now();
            let (a, b) = tokio::join!(client.close(), client.close());
            for result in [a, b, client.close().await] {
                let Err(qga::Error::Io(error)) = result else {
                    panic!("shutdown error lost")
                };
                if stall {
                    assert_eq!(error.kind(), io::ErrorKind::TimedOut);
                } else {
                    assert_eq!(error.to_string(), "peer shutdown failed");
                }
            }
            assert!(start.elapsed() <= qga::DEFAULT_RPC_TIMEOUT + Duration::from_millis(1));
            tokio::task::yield_now().await;
            assert_eq!(drops.load(Ordering::SeqCst), 1);
        }
    }

    #[tokio::test]
    async fn monitor_retains_shutdown_error_even_after_protocol_fault() {
        let ctx = qmp::Context::default();
        let drops = Arc::new(AtomicUsize::new(0));
        let stream=Fault {
            replies:concat!(
                "{\"QMP\":{\"version\":{\"qemu\":{\"major\":9,\"minor\":2,\"micro\":0},\"package\":\"\"},\"capabilities\":[]}}\n",
                "{\"id\":1,\"return\":{}}\n",
                "{\"id\":2,\"return\":{\"UUID\":\"12345678-1234-5678-9abc-123456789abc\"}}\n",
                "{\"id\":999,\"return\":{}}\n"
            ).as_bytes(),
            stall:false,
            drops:drops.clone()
        };
        let client = qmp::Client::new(
            &ctx,
            stream,
            "12345678-1234-5678-9abc-123456789abc",
            qmp::Options::default(),
        )
        .await
        .unwrap();
        assert!(matches!(
            client.query_status(&ctx).await,
            Err(qmp::Error::Protocol)
        ));
        for _ in 0..2 {
            assert_eq!(
                client.close().await.unwrap_err().to_string(),
                "peer shutdown failed"
            );
        }
        assert_eq!(drops.load(Ordering::SeqCst), 1);
    }
}
