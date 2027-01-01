//! QEMU Guest Agent protocol over an exclusively owned private stream.
//! Only the lifecycle owner may authorize input, connect, or cancel guest work.
use crate::channel::{Channel, Reader, Shutdown};
use std::{collections::BTreeMap, io, sync::Arc, time::Duration};
use tokio::io::{AsyncRead, AsyncWrite, AsyncWriteExt};
use tokio::sync::{Mutex, MutexGuard};
use tokio::time::Instant;

#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod boot;
mod context;
mod error;
mod protocol;
pub mod readiness;
#[cfg(test)]
mod tests;

pub use context::Context;
pub use error::{Error, Result};

pub const MAX_ARGS: usize = 64;
pub const MAX_PATH_BYTES: usize = 4096;
pub const MAX_ARGUMENT_BYTES: usize = 64 << 10;
pub const MAX_STDIN_BYTES: usize = 256 << 10;
pub const MAX_REQUEST_BYTES: usize = 512 << 10;
pub const MAX_FRAME_BYTES: usize = 1 << 20;
pub const MAX_SYNC_BYTES: usize = 2 << 20;
pub const MAX_OUTPUT_BYTES: usize = 256 << 10;
pub const MAX_COMMANDS: usize = 32;
pub const DEFAULT_RPC_TIMEOUT: Duration = Duration::from_secs(2);
pub const MAX_RPC_TIMEOUT: Duration = Duration::from_secs(5);
/// For a machine that has started. Under load its agent answers late.
const PATIENCE: Duration = Duration::from_secs(30);

#[derive(Default, Debug, Clone, Copy)]
pub struct Options {
    /// Includes the wait for the exclusive RPC slot. Zero selects the default.
    pub rpc_timeout: Duration,
}

#[derive(Clone, Default)]
pub struct Command {
    pub path: String,
    pub args: Vec<String>,
    pub stdin: Vec<u8>,
}

impl Command {
    fn validate(&self) -> Result<()> {
        if self.path.is_empty()
            || self.path.len() > MAX_PATH_BYTES
            || self.args.len() > MAX_ARGS
            || self.stdin.len() > MAX_STDIN_BYTES
        {
            return Err(Error::InvalidCommand);
        }
        let mut remaining = MAX_ARGUMENT_BYTES;
        for value in std::iter::once(&self.path).chain(&self.args) {
            if value.contains('\0') || value.len() > remaining {
                return Err(Error::InvalidCommand);
            }
            remaining -= value.len();
        }
        Ok(())
    }
}

/// Neither the agent PID nor a serializable identifier grants access. The
/// allocation identifies the owning client, and the request ID never wraps.
#[derive(Clone, Default, Debug)]
pub struct Handle {
    owner: Arc<()>,
    key: i64,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Status {
    pub exited: bool,
    pub exit_code: Option<i64>,
    pub signal: Option<i64>,
    pub stdout: Vec<u8>,
    pub stderr: Vec<u8>,
}

struct State {
    reader: Option<Channel>,
    id: i64,
    handles: BTreeMap<i64, i64>,
}

pub struct Client {
    shutdown: Shutdown,
    owner: Arc<()>,
    timeout: Duration,
    closed: Context,
    state: Mutex<State>,
}

impl Client {
    /// Supply fresh host entropy for each handshake. No stream is returned
    /// following a failed sync, including an explicit stale error response.
    pub async fn new(
        ctx: &Context,
        transport: impl AsyncRead + AsyncWrite + Unpin + Send + 'static,
        options: Options,
        entropy: impl FnOnce(&mut [u8; 8]) -> io::Result<()>,
    ) -> Result<Self> {
        if options.rpc_timeout > MAX_RPC_TIMEOUT {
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
            owner: Arc::new(()),
            closed: Context::default(),
            state: Mutex::new(State {
                reader: Some(channel),
                id: 0,
                handles: BTreeMap::new(),
            }),
        };
        let op = ctx.child(Instant::now() + client.timeout);
        let mut nonce = [0; 8];
        op.check()?;
        entropy(&mut nonce)?;
        let nonce = i64::from_be_bytes(nonce) & i64::MAX;
        client
            .acquire(&op)
            .await?
            .exchange(&op, &client.closed, protocol::Request::Sync(nonce))
            .await?;
        Ok(client)
    }

    /// A start asks again after a short time, because nobody may listen yet. Once
    /// the agent has answered, a late answer means a slow machine and not a lost
    /// one, and to give up on it ends the machine.
    pub fn patient(mut self) -> Self {
        self.timeout = PATIENCE;
        self
    }

    /// Close the channel only. A guest process may still be running.
    pub async fn close(&self) -> Result<()> {
        self.closed.cancel();
        self.shutdown
            .finish(async {
                self.state.lock().await.reader.take();
            })
            .await?;
        Ok(())
    }

    async fn acquire(&self, ctx: &Context) -> Result<MutexGuard<'_, State>> {
        ctx.check()?;
        let guard = tokio::select! {
            biased;
            _ = ctx.cancelled() => return Err(ctx.check().err().unwrap_or(Error::Cancelled)),
            _ = self.closed.cancelled() => return Err(Error::Closed),
            guard = self.state.lock() => guard,
        };
        ctx.check()?;
        if guard.reader.is_none() {
            return Err(Error::Closed);
        }
        Ok(guard)
    }

    /// Issue one request. An accepted PID proves only that the agent replied.
    pub async fn start_command(&self, ctx: &Context, command: &Command) -> Result<Handle> {
        command.validate()?;
        let op = ctx.child(Instant::now() + self.timeout);
        let mut state = self.acquire(&op).await?;
        if state.handles.len() >= MAX_COMMANDS {
            return Err(Error::Capacity);
        }
        let data = state
            .exchange(&op, &self.closed, protocol::Request::Start(command))
            .await?;
        let pid = match protocol::pid(&data) {
            Ok(pid) if !state.handles.values().any(|v| *v == pid) => pid,
            _ => {
                state.reader.take();
                return Err(Error::StartUncertain(Box::new(Error::Protocol)));
            }
        };
        let key = state.id;
        state.handles.insert(key, pid);
        Ok(Handle {
            owner: self.owner.clone(),
            key,
        })
    }

    /// A correlated rejection also retires the handle, preventing later PID reuse.
    pub async fn command_status(&self, ctx: &Context, handle: &Handle) -> Result<Status> {
        if !Arc::ptr_eq(&self.owner, &handle.owner) {
            return Err(Error::InvalidHandle);
        }
        let op = ctx.child(Instant::now() + self.timeout);
        let mut state = self.acquire(&op).await?;
        let pid = *state.handles.get(&handle.key).ok_or(Error::InvalidHandle)?;
        let result = state
            .exchange(&op, &self.closed, protocol::Request::Poll(pid))
            .await
            .and_then(|data| protocol::status(&data));
        match &result {
            Ok(status) if !status.exited => {}
            Ok(_) | Err(Error::Remote { .. } | Error::OutputTruncated) => {
                state.handles.remove(&handle.key);
            }
            Err(_) => {
                state.reader.take();
            }
        }
        result
    }
}

impl State {
    async fn exchange(
        &mut self,
        ctx: &Context,
        closed: &Context,
        request: protocol::Request<'_>,
    ) -> Result<Vec<u8>> {
        ctx.check()?;
        let Some(id) = self.id.checked_add(1) else {
            self.reader.take();
            return Err(Error::Limit("request ID exhausted"));
        };
        self.id = id;
        let bytes = request.encode(id)?;
        // Future cancellation at any I/O await drops the stream permanently.
        let mut channel = self.reader.take().ok_or(Error::Closed)?;
        let reader = channel.reader();
        let mut sent = false;
        let result = tokio::select! {
            biased;
            _ = ctx.cancelled() => Err(ctx.check().err().unwrap_or(Error::Cancelled)),
            _ = closed.cancelled() => Err(Error::Closed),
            result = async {
                ctx.check()?;
                let n = reader.get_mut().write(&bytes).await?;
                sent = n > 0;
                if n != bytes.len() { return Err(Error::Io(io::ErrorKind::WriteZero.into())); }
                reader.get_mut().flush().await?;
                request.read(reader, id, ctx).await
            } => result,
        };
        let result = match ctx.check().and(result) {
            Ok(_) if closed.is_cancelled() => Err(Error::Closed),
            other => other,
        };
        if result.is_ok() || matches!(result, Err(Error::Remote { .. })) {
            self.reader = Some(channel);
        } else if sent && matches!(request, protocol::Request::Start(_)) {
            return result.map_err(|e| Error::StartUncertain(Box::new(e)));
        }
        result
    }
}
