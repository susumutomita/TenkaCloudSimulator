//! One end of a connection on the card, for ordinary asynchronous I/O.
use super::*;
use std::{
    io,
    task::{Context as Task, Poll},
};
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};

/// Dropping it closes the connection in order.
pub struct Stream<R: Resource> {
    nic: Arc<Nic<R>>,
    id: tcp::Id,
}
impl<R: Resource> Stream<R> {
    pub(super) fn new(nic: Arc<Nic<R>>, id: tcp::Id) -> Self {
        Self { nic, id }
    }
    /// Every later answer passes at most the number of hosts given to this.
    /// It stays usable while another owner serves the stream.
    pub fn hop_limit(&self) -> impl Fn(u8) + Send + Sync + 'static {
        let (nic, id) = (self.nic.clone(), self.id);
        move |hops| nic.stack().set_hop_limit(id, hops)
    }
}
impl<R: Resource> Drop for Stream<R> {
    fn drop(&mut self) {
        self.nic.stack().release(self.id);
        self.nic.wake.notify_one();
    }
}

fn io_error(e: tcp::Error) -> io::Error {
    let kind = match e {
        tcp::Error::Refused => io::ErrorKind::ConnectionRefused,
        tcp::Error::Reset => io::ErrorKind::ConnectionReset,
        tcp::Error::Expired => io::ErrorKind::TimedOut,
        tcp::Error::Closed => io::ErrorKind::NotConnected,
        tcp::Error::Config | tcp::Error::Budget => io::ErrorKind::Other,
    };
    io::Error::new(kind, e)
}

impl<R: Resource> AsyncRead for Stream<R> {
    fn poll_read(
        self: Pin<&mut Self>,
        cx: &mut Task<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        let free = buf.initialize_unfilled();
        let n = ready!(self.nic.stack().read(self.id, free, cx.waker())).map_err(io_error)?;
        buf.advance(n);
        // The guest may send more now.
        self.nic.wake.notify_one();
        Poll::Ready(Ok(()))
    }
}
impl<R: Resource> AsyncWrite for Stream<R> {
    fn poll_write(self: Pin<&mut Self>, cx: &mut Task<'_>, b: &[u8]) -> Poll<io::Result<usize>> {
        let n = ready!(self.nic.stack().write(self.id, b, cx.waker())).map_err(io_error)?;
        self.nic.wake.notify_one();
        Poll::Ready(Ok(n))
    }
    fn poll_flush(self: Pin<&mut Self>, _: &mut Task<'_>) -> Poll<io::Result<()>> {
        Poll::Ready(Ok(()))
    }
    fn poll_shutdown(self: Pin<&mut Self>, _: &mut Task<'_>) -> Poll<io::Result<()>> {
        self.nic.stack().finish(self.id);
        self.nic.wake.notify_one();
        Poll::Ready(Ok(()))
    }
}
