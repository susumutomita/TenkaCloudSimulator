use super::*;
use std::{
    io,
    pin::Pin,
    task::{Context as Task, Poll},
};
use tokio::io::ReadBuf;

type Receipt = std::result::Result<Instant, Arc<io::Error>>;

pub(super) struct Closure(watch::Sender<Option<Receipt>>);
impl Default for Closure {
    fn default() -> Self {
        Self(watch::channel(None).0)
    }
}
impl Closure {
    pub(super) fn closed_at(&self) -> Option<Instant> {
        self.0.borrow().as_ref()?.as_ref().ok().copied()
    }
    pub(super) async fn wait(&self, ctx: &Context) -> Result<Instant> {
        let mut rx = self.0.subscribe();
        tokio::select! {
            biased;
            v=rx.wait_for(Option::is_some)=>Ok(v?.clone().context(PENDING)??),
            _=ctx.cancelled()=>{ctx.check()?;bail!(PENDING)}
        }
    }
}

pub(super) struct Channel<P: Provider> {
    stream: Option<P::Stream>,
    return_stream: Option<tokio::sync::oneshot::Sender<P::Stream>>,
    provider: Arc<P>,
    entry: Arc<Entry>,
    lifetime: Context,
    pub(super) closed: Arc<Closure>,
}

impl<P: Provider> Channel<P> {
    pub(super) fn new(
        stream: P::Stream,
        provider: Arc<P>,
        entry: Arc<Entry>,
        lifetime: Context,
    ) -> Self {
        Self {
            stream: Some(stream),
            return_stream: None,
            provider,
            entry,
            lifetime,
            closed: Arc::default(),
        }
    }
    // Before the driver has accepted ownership it can still reject a
    // now-expired lifetime. Recover the raw stream on that precise path,
    // close it once and retain the outcome with this attempt.
    pub(super) async fn handshake(
        mut self,
        ctx: &Context,
        uuid: &str,
    ) -> std::result::Result<Driver, session::InitError> {
        let (tx, rx) = tokio::sync::oneshot::channel();
        self.return_stream = Some(tx);
        let closed = self.closed.clone();
        let result = Driver::new(ctx, self, uuid).await;
        if matches!(&result,Err(e) if e.driver.is_none())
            && let Ok(mut stream) = rx.await
        {
            let receipt = stream
                .shutdown()
                .await
                .map(|_| Instant::now())
                .map_err(Arc::new);
            closed.0.send_replace(Some(receipt));
        }
        result
    }
    fn raw(&mut self) -> Pin<&mut P::Stream> {
        Pin::new(
            self.stream
                .as_mut()
                .expect("transport is returned only during drop"),
        )
    }
    fn check(&self) -> io::Result<()> {
        if self.lifetime.is_cancelled() || !self.provider.current(&self.entry) {
            return Err(io::Error::other(PENDING));
        }
        Ok(())
    }
}
impl<P: Provider> Drop for Channel<P> {
    fn drop(&mut self) {
        self.lifetime.cancel();
        if let (Some(tx), Some(stream)) = (self.return_stream.take(), self.stream.take())
            && tx.send(stream).is_ok()
        {
            return;
        }
        self.closed.0.send_if_modified(|status| {
            if status.is_some() {
                return false;
            }
            *status = Some(Err(Arc::new(io::Error::other(
                "transport close unconfirmed",
            ))));
            true
        });
    }
}

impl<P: Provider> AsyncRead for Channel<P> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Task<'_>,
        dst: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        self.check()?;
        let previous = dst.filled().len();
        let result = self.raw().poll_read(cx, dst);
        if let Err(e) = self.check() {
            dst.filled_mut()[previous..].fill(0);
            dst.set_filled(previous);
            return Poll::Ready(Err(e));
        }
        result
    }
}
impl<P: Provider> AsyncWrite for Channel<P> {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Task<'_>,
        data: &[u8],
    ) -> Poll<io::Result<usize>> {
        self.check()?;
        self.raw().poll_write(cx, data)
    }
    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Task<'_>) -> Poll<io::Result<()>> {
        self.check()?;
        self.raw().poll_flush(cx)
    }
    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Task<'_>) -> Poll<io::Result<()>> {
        if let Some(result) = self.closed.0.borrow().clone() {
            return Poll::Ready(result.map(|_| ()).map_err(io::Error::other));
        }
        self.lifetime.cancel();
        self.return_stream = None;
        let result = std::task::ready!(self.raw().poll_shutdown(cx));
        let receipt = result.map(|_| Instant::now()).map_err(Arc::new);
        self.closed.0.send_replace(Some(receipt.clone()));
        Poll::Ready(receipt.map(|_| ()).map_err(io::Error::other))
    }
}
