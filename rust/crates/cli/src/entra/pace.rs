//! How long one connection waits for its peer.
use std::{
    io,
    pin::Pin,
    sync::{Arc, Mutex, PoisonError},
    task::{Context, Poll, ready},
    time::Duration,
};
use tokio::{
    io::{AsyncRead, AsyncWrite, ReadBuf},
    time::{Instant, Sleep, sleep, sleep_until},
};

#[derive(Clone, Copy)]
pub(crate) struct Limits {
    /// The size of a request line with its headers.
    pub(crate) head_bytes: usize,
    /// The TLS handshake, and the request line with its headers.
    pub(crate) head: Duration,
    /// The whole request.
    pub(crate) request: Duration,
    /// A peer that takes no more of the answer.
    pub(crate) reply: Duration,
    /// Between two requests.
    pub(crate) idle: Duration,
}

impl Limits {
    /// The reader takes one more buffer than the declared limit.
    pub(crate) const fn heads(bytes: usize) -> usize {
        bytes + 4096
    }
}

#[derive(Clone, Copy)]
enum Wait {
    Head {
        until: Instant,
        request: Instant,
    },
    /// The handler has its own time.
    Handler,
    Next(Instant),
}

pub(crate) struct Pace {
    limits: Limits,
    wait: Mutex<Wait>,
}

impl Pace {
    pub(crate) fn new(limits: Limits) -> Self {
        Self {
            limits,
            wait: Mutex::new(Self::head(&limits)),
        }
    }

    fn head(limits: &Limits) -> Wait {
        let now = Instant::now();
        Wait::Head {
            until: now + limits.head,
            request: now + limits.request,
        }
    }

    fn replace(&self, change: impl FnOnce(Wait) -> Wait) -> Wait {
        let mut wait = self.wait.lock().unwrap_or_else(PoisonError::into_inner);
        let before = *wait;
        *wait = change(before);
        before
    }

    fn arrived(&self) {
        self.replace(|wait| match wait {
            Wait::Next(_) => Self::head(&self.limits),
            other => other,
        });
    }

    /// The headers are complete. Returns when the body has to be complete.
    pub(crate) fn hand_over(&self) -> Instant {
        match self.replace(|_| Wait::Handler) {
            Wait::Head { request, .. } => request,
            _ => Instant::now() + self.limits.request,
        }
    }

    /// The answer is complete, and the next request can come.
    pub(crate) fn rest(&self) {
        self.replace(|_| Wait::Next(Instant::now() + self.limits.idle));
    }

    fn until(&self) -> Option<Instant> {
        match self.replace(|wait| wait) {
            Wait::Head { until, .. } | Wait::Next(until) => Some(until),
            Wait::Handler => None,
        }
    }
}

/// Ends the connection of a peer that is too slow.
pub(crate) struct Paced<S> {
    stream: S,
    pace: Arc<Pace>,
    reading: Pin<Box<Sleep>>,
    writing: Option<Pin<Box<Sleep>>>,
}

impl<S> Paced<S> {
    pub(crate) fn new(stream: S, pace: Arc<Pace>) -> Self {
        Self {
            stream,
            pace,
            reading: Box::pin(sleep(Duration::ZERO)),
            writing: None,
        }
    }

    fn written<T>(
        &mut self,
        context: &mut Context<'_>,
        result: Poll<io::Result<T>>,
    ) -> Poll<io::Result<T>> {
        if result.is_ready() {
            self.writing = None;
            return result;
        }
        let reply = self.pace.limits.reply;
        let limit = self.writing.get_or_insert_with(|| Box::pin(sleep(reply)));
        ready!(limit.as_mut().poll(context));
        Poll::Ready(Err(io::ErrorKind::TimedOut.into()))
    }
}

impl<S: AsyncRead + Unpin> AsyncRead for Paced<S> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        context: &mut Context<'_>,
        buffer: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        let before = buffer.filled().len();
        let result = Pin::new(&mut self.stream).poll_read(context, buffer);
        if result.is_ready() {
            if buffer.filled().len() > before {
                self.pace.arrived();
            }
            return result;
        }
        let Some(until) = self.pace.until() else {
            return Poll::Pending;
        };
        if self.reading.deadline() != until {
            self.reading.set(sleep_until(until));
        }
        ready!(self.reading.as_mut().poll(context));
        Poll::Ready(Err(io::ErrorKind::TimedOut.into()))
    }
}

impl<S: AsyncWrite + Unpin> AsyncWrite for Paced<S> {
    fn poll_write(
        mut self: Pin<&mut Self>,
        context: &mut Context<'_>,
        bytes: &[u8],
    ) -> Poll<io::Result<usize>> {
        let result = Pin::new(&mut self.stream).poll_write(context, bytes);
        self.written(context, result)
    }

    fn poll_flush(mut self: Pin<&mut Self>, context: &mut Context<'_>) -> Poll<io::Result<()>> {
        let result = Pin::new(&mut self.stream).poll_flush(context);
        self.written(context, result)
    }

    fn poll_shutdown(mut self: Pin<&mut Self>, context: &mut Context<'_>) -> Poll<io::Result<()>> {
        let result = Pin::new(&mut self.stream).poll_shutdown(context);
        self.written(context, result)
    }
}
