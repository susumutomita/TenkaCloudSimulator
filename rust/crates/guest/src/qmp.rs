//! Lifecycle control on a private, already authorized QMP stream.
//! Dropping or closing a stream never establishes process exit or lease release.
use crate::channel::{Channel, Shutdown};
use std::io;
use std::time::Duration;
use tokio::io::{AsyncBufReadExt, AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};
use tokio::sync::{Mutex, watch};
use tokio::time::Instant;

mod error;
mod protocol;
#[cfg(test)]
mod tests;

pub use error::{Error, Result};

pub const DEFAULT_RPC_TIMEOUT: Duration = Duration::from_secs(2);
pub const MAX_RPC_TIMEOUT: Duration = Duration::from_secs(5);
pub const MAX_FRAME_BYTES: usize = 64 << 10;
pub const MAX_EVENTS: usize = 32;

#[derive(Default, Debug, Clone, Copy)]
pub struct Options {
    /// Zero selects DEFAULT_RPC_TIMEOUT.
    pub rpc_timeout: Duration,
}

/// A point-in-time observation. Pausing CPUs does not stop host device I/O.
#[derive(Debug, PartialEq, Eq)]
pub struct Status {
    pub running: bool,
    pub state: String,
}

/// Clones share cancellation. Call cancel and await the operation to observe
/// whether a control outcome is uncertain. Dropping an in-flight future also
/// discards its stream but cannot report an acknowledgement.
#[derive(Clone, Default)]
pub struct Context {
    deadline: Option<Instant>,
    cancelled: Signal,
}

impl Context {
    pub fn until(deadline: Instant) -> Self {
        Self {
            deadline: Some(deadline),
            ..Self::default()
        }
    }

    pub fn cancel(&self) {
        self.cancelled.set();
    }
}

#[derive(Clone)]
struct Signal(watch::Sender<bool>);

impl Default for Signal {
    fn default() -> Self {
        Self(watch::channel(false).0)
    }
}

impl Signal {
    fn set(&self) {
        self.0.send_replace(true);
    }

    async fn wait(&self) {
        let mut rx = self.0.subscribe();
        let _ = rx.wait_for(|set| *set).await;
    }
}

struct StreamState {
    channel: Channel,
    id: u64,
}

pub struct Client {
    shutdown: Shutdown,
    stream: Mutex<Option<StreamState>>,
    closed: Signal,
    timeout: Duration,
}

impl Client {
    /// Takes exclusive ownership even on invalid options or handshake failure.
    pub async fn new(
        ctx: &Context,
        transport: impl AsyncRead + AsyncWrite + Unpin + Send + 'static,
        expected_uuid: &str,
        options: Options,
    ) -> Result<Self> {
        if options.rpc_timeout > MAX_RPC_TIMEOUT || !protocol::valid_uuid(expected_uuid) {
            return Err(Error::Options);
        }

        let timeout = if options.rpc_timeout.is_zero() {
            DEFAULT_RPC_TIMEOUT
        } else {
            options.rpc_timeout
        };
        let (channel, shutdown) = Channel::new(transport, timeout);
        let client = Self {
            shutdown,
            timeout,
            stream: Mutex::new(Some(StreamState { channel, id: 0 })),
            closed: Signal::default(),
        };
        client
            .run(ctx, async |op| {
                protocol::greeting(&op.frame().await?)?;
                protocol::empty(&op.exchange("qmp_capabilities").await?)?;
                protocol::identity(&op.exchange("query-uuid").await?, expected_uuid)
            })
            .await?;
        Ok(client)
    }

    /// Interrupt outstanding work. This closes only the transport.
    pub async fn close(&self) -> Result<()> {
        self.closed.set();
        self.shutdown
            .finish(async {
                self.stream.lock().await.take();
            })
            .await?;
        Ok(())
    }

    pub async fn query_status(&self, ctx: &Context) -> Result<Status> {
        self.run(ctx, async |op| op.status().await).await
    }

    pub async fn stop(&self, ctx: &Context) -> Result<Status> {
        self.run(ctx, async |op| {
            protocol::empty(&op.exchange("stop").await?)?;
            let status = op.status().await?;
            if status.running || status.state != "paused" {
                return Err(Error::NotPaused);
            }
            Ok(status)
        })
        .await
    }

    /// Resume a UUID-verified VM. Verify CPU state separately from guest readiness.
    pub async fn activate(&self, ctx: &Context) -> Result<Status> {
        self.run(ctx, async |op| {
            let status = op.status().await?;
            if status.running || !matches!(status.state.as_str(), "paused" | "prelaunch") {
                return Err(Error::NotPaused);
            }
            protocol::empty(&op.exchange("cont").await?)?;
            let status = op.status().await?;
            if !status.running || status.state != "running" {
                return Err(Error::Protocol);
            }
            Ok(status)
        })
        .await
    }

    /// Only an explicit acknowledgement succeeds. The owner must still reap QEMU.
    pub async fn quit(&self, ctx: &Context) -> Result<()> {
        self.run(ctx, async |op| protocol::empty(&op.exchange("quit").await?))
            .await
    }

    async fn run<T>(
        &self,
        ctx: &Context,
        call: impl AsyncFnOnce(&mut Operation) -> Result<T>,
    ) -> Result<T> {
        let timeout = Instant::now() + self.timeout;
        let deadline = ctx.deadline.map_or(timeout, |d| d.min(timeout));
        // One timer covers waiting for exclusive access and every exchange.
        let interrupted = async {
            tokio::select! {
                biased;
                _ = ctx.cancelled.wait() => Error::Cancelled,
                _ = self.closed.wait() => Error::Closed,
                _ = tokio::time::sleep_until(deadline) => Error::Deadline,
            }
        };
        tokio::pin!(interrupted);
        let mut guard = tokio::select! {
            biased;
            err = &mut interrupted => return Err(err),
            guard = self.stream.lock() => guard,
        };
        if Instant::now() >= deadline {
            return Err(Error::Deadline);
        }
        // Taking the stream out is the cancellation guard. A dropped future
        // cannot leave a half-read response available to another operation.
        let mut op = Operation {
            stream: guard.take().ok_or(Error::Closed)?,
            deadline,
            cancelled: ctx.cancelled.clone(),
            closed: self.closed.clone(),
            events: 0,
            sent: None,
        };
        let result = tokio::select! {
            biased;
            err = &mut interrupted => Err(err),
            result = call(&mut op) => result,
        };
        match (op.sent, result) {
            (Some(command), Err(source)) => Err(Error::ControlUncertain {
                command,
                source: Box::new(source),
            }),
            (Some("quit"), Ok(value)) => Ok(value),
            (_, result @ (Ok(_) | Err(Error::Remote { .. } | Error::NotPaused))) => {
                *guard = Some(op.stream);
                result
            }
            (_, Err(err)) => Err(err),
        }
    }
}

struct Operation {
    stream: StreamState,
    deadline: Instant,
    cancelled: Signal,
    closed: Signal,
    events: usize,
    sent: Option<&'static str>,
}

impl Operation {
    fn check_context(&self) -> Result<()> {
        if *self.cancelled.0.borrow() {
            return Err(Error::Cancelled);
        }
        if *self.closed.0.borrow() {
            return Err(Error::Closed);
        }
        if Instant::now() >= self.deadline {
            Err(Error::Deadline)
        } else {
            Ok(())
        }
    }

    async fn frame(&mut self) -> Result<Vec<u8>> {
        self.check_context()?;
        let mut frame = Vec::new();
        self.stream
            .channel
            .reader()
            .take((MAX_FRAME_BYTES + 2) as u64)
            .read_until(b'\n', &mut frame)
            .await?;
        if frame.len() > MAX_FRAME_BYTES + 1 {
            return Err(Error::Limit);
        }
        if frame.last() != Some(&b'\n') {
            return Err(io::ErrorKind::UnexpectedEof.into());
        }
        protocol::validate(&mut frame)?;
        Ok(frame)
    }

    async fn status(&mut self) -> Result<Status> {
        protocol::status(&self.exchange("query-status").await?)
    }

    async fn exchange(&mut self, command: &'static str) -> Result<Vec<u8>> {
        let id = self.stream.id.checked_add(1).ok_or(Error::Limit)?;
        self.stream.id = id;
        let control = matches!(command, "stop" | "quit" | "cont");
        let request = format!("{{\"execute\":\"{command}\",\"id\":{id}}}\n");
        let mut bytes = request.as_bytes();
        while !bytes.is_empty() {
            self.check_context()?;
            let n = self.stream.channel.reader().get_mut().write(bytes).await?;
            if n == 0 {
                return Err(io::ErrorKind::WriteZero.into());
            }
            if control {
                self.sent = Some(command);
            }
            bytes = bytes.get(n..).ok_or(Error::Protocol)?;
        }
        self.stream.channel.reader().get_mut().flush().await?;
        loop {
            let frame = self.frame().await?;
            let reply = protocol::response(&frame, id);
            self.check_context()?;
            match reply {
                Ok(None) => {
                    self.events += 1;
                    if self.events > MAX_EVENTS {
                        return Err(Error::Limit);
                    }
                }
                Ok(Some(data)) => return Ok(data.to_vec()),
                Err(err) => {
                    // A rejected control is definite. A rejected status check
                    // after an accepted control still leaves its outcome unknown.
                    if control && matches!(err, Error::Remote { .. }) {
                        self.sent = None;
                    }
                    return Err(err);
                }
            }
        }
    }
}
