//! The guest agent of one booting machine, over its private socket.
use super::{
    Client, Context, Error, Options, Result,
    readiness::{self, Attempt, Close, Failure, Ops, Tracked},
};
use std::{
    io,
    path::Path,
    pin::Pin,
    sync::Mutex,
    task::{Context as Task, Poll},
    time::Duration,
};
use tokio::{
    io::{AsyncRead, AsyncWrite, ReadBuf},
    net::UnixStream,
    time::sleep,
};

const PAUSE: Duration = Duration::from_millis(100);

/// The connection is gone as soon as it is closed, whoever still holds it.
#[derive(Debug)]
struct Socket(Mutex<Option<UnixStream>>);
impl Close for Socket {
    fn close(&self) -> Result<()> {
        self.0.lock().unwrap().take();
        Ok(())
    }
}
struct Shared(Tracked<Socket>);
impl Shared {
    fn with<T>(
        &self,
        run: impl FnOnce(Pin<&mut UnixStream>) -> Poll<io::Result<T>>,
    ) -> Poll<io::Result<T>> {
        match self.0.transport().0.lock().unwrap().as_mut() {
            Some(stream) => run(Pin::new(stream)),
            None => Poll::Ready(Err(io::ErrorKind::NotConnected.into())),
        }
    }
}
impl AsyncRead for Shared {
    fn poll_read(
        self: Pin<&mut Self>,
        cx: &mut Task<'_>,
        b: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        self.with(|s| s.poll_read(cx, b))
    }
}
impl AsyncWrite for Shared {
    fn poll_write(self: Pin<&mut Self>, cx: &mut Task<'_>, b: &[u8]) -> Poll<io::Result<usize>> {
        self.with(|s| s.poll_write(cx, b))
    }
    fn poll_flush(self: Pin<&mut Self>, cx: &mut Task<'_>) -> Poll<io::Result<()>> {
        self.with(|s| s.poll_flush(cx))
    }
    fn poll_shutdown(self: Pin<&mut Self>, cx: &mut Task<'_>) -> Poll<io::Result<()>> {
        self.with(|s| s.poll_shutdown(cx))
    }
}

struct Unix<E>(E);
impl<E: Fn(&mut [u8]) -> io::Result<()> + Sync + Send> Ops for Unix<E> {
    type Transport = Socket;
    type Client = Client;
    async fn dial(&mut self, ctx: &Context, path: &str) -> Attempt<Socket> {
        tokio::select! {
            _ = ctx.cancelled() => (None, Some(ctx.check().err().unwrap_or(Error::Cancelled))),
            result = UnixStream::connect(path) => match result {
                Ok(stream) => (Some(Socket(Mutex::new(Some(stream)))), None),
                Err(e) => (None, Some(Error::Io(e))),
            },
        }
    }
    async fn handshake(&mut self, ctx: &Context, transport: Tracked<Socket>) -> Attempt<Client> {
        match Client::new(ctx, Shared(transport), Options::default(), |b| (self.0)(b)).await {
            Ok(client) => (Some(client), None),
            Err(e) => (None, Some(e)),
        }
    }
    async fn pause(&mut self, ctx: &Context) -> Result<()> {
        tokio::select! {
            _ = ctx.cancelled() => ctx.check(),
            _ = sleep(PAUSE) => Ok(()),
        }
    }
    fn busy(&self, e: &Error) -> bool {
        readiness::listener_busy(e)
    }
}

/// Waits until the agent of the guest answers. An answer is the first proof
/// that its operating system runs. Nothing is executed in the guest.
pub async fn connect(
    ctx: &Context,
    socket: &Path,
    entropy: impl Fn(&mut [u8]) -> io::Result<()> + Send + Sync,
) -> anyhow::Result<Client> {
    let path = socket
        .to_str()
        .ok_or_else(|| anyhow::anyhow!("invalid guest agent socket"))?;
    readiness::await_canonical(Some(ctx), path, &mut Unix(entropy))
        .await
        .map_err(|failure| match failure {
            Failure::Dial { error, .. }
            | Failure::Pending { error, .. }
            | Failure::Error(error) => error.into(),
            Failure::Lease(Some(error)) => error.into(),
            Failure::Lease(None) | Failure::UncertainClose { .. } => {
                anyhow::anyhow!("the guest agent is not available")
            }
        })
}
