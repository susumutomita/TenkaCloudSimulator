//! A single PTY session on an already retained, private transport. The
//! trusted owner authorizes the guest and retains this driver across reads.
//! Neither transport cleanup nor local revocation represents a guest Exit.
mod error;
mod protocol;
#[cfg(test)]
mod tests;
mod transport;

pub use crate::qga::Context;
pub use error::{Error, InitError, Result};
use error::{check, interrupted};
pub use protocol::{Codec, Frame, Id, Kind, MAX_PAYLOAD, size, valid_uuid};
use std::time::Duration;
use tokio::io::{AsyncRead, AsyncWrite};
use tokio::sync::{Mutex, mpsc, oneshot, watch};
use tokio::time::Instant;

pub const MAX_LIFETIME: Duration = Duration::from_secs(12 * 60 * 60);
const IO_TIMEOUT: Duration = Duration::from_secs(5);

#[derive(Clone)]
enum State {
    Idle,
    Starting(Id),
    Ready(Id),
    Finished(Result<()>),
}

#[derive(Clone)]
struct Shared {
    state: watch::Sender<State>,
    ending: watch::Sender<bool>,
    lifetime: Context,
}

impl Shared {
    fn finish(&self, reason: Result<()>) {
        self.state.send_if_modified(|s| {
            if matches!(s, State::Finished(_)) {
                return false;
            }
            *s = State::Finished(reason);
            true
        });
    }

    fn finished(&self) -> Option<Result<()>> {
        match &*self.state.borrow() {
            State::Finished(result) => Some(result.clone()),
            _ => None,
        }
    }

    async fn done(&self) -> Result<()> {
        let mut rx = self.state.subscribe();
        let _ = rx.wait_for(|s| matches!(s, State::Finished(_))).await;
        self.finished().unwrap_or(Err(Error::Closed))
    }
}

struct Write {
    frame: Frame,
    ack: oneshot::Sender<()>,
}

pub struct Driver {
    shared: Shared,
    writer: mpsc::Sender<Write>,
    output: Mutex<mpsc::Receiver<Vec<u8>>>,
    cleanup: watch::Receiver<Option<Result<()>>>,
}

impl Drop for Driver {
    fn drop(&mut self) {
        self.revoke();
    }
}

// Abandoning Open or Terminate after a state change must not leave an
// unsupervised session. Cancelling a single output read is different.
struct Pending<'a>(Option<&'a Driver>);
impl Drop for Pending<'_> {
    fn drop(&mut self) {
        if let Some(driver) = self.0 {
            driver.revoke();
        }
    }
}

impl Driver {
    pub async fn new(
        ctx: &Context,
        stream: impl AsyncRead + AsyncWrite + Send + Unpin + 'static,
        expected_uuid: &str,
    ) -> std::result::Result<Self, InitError> {
        let invalid = |error| InitError {
            error,
            driver: None,
        };
        if !valid_uuid(expected_uuid) {
            return Err(invalid(Error::Protocol));
        }
        let now = Instant::now();
        let bound = ctx
            .deadline()
            .filter(|&t| t > now && t - now <= MAX_LIFETIME)
            .ok_or_else(|| invalid(Error::Lifetime))?;
        let shared = Shared {
            state: watch::channel(State::Idle).0,
            ending: watch::channel(false).0,
            lifetime: ctx.clone(),
        };
        let (writer, requests) = mpsc::channel(1);
        let (output, rx) = mpsc::channel(32);
        let (cleaned, cleanup) = watch::channel(None);
        let driver = Driver {
            shared: shared.clone(),
            writer,
            output: Mutex::new(rx),
            cleanup,
        };
        let mut codec = Codec::new(stream);
        let hello = tokio::select! {
            biased;
            err=interrupted(ctx)=>Err(err),
            _=tokio::time::sleep_until(bound.min(now+IO_TIMEOUT))=>Err(Error::Deadline),
            result=codec.read()=>result.and_then(|f| {
                if f.kind!=Kind::Hello || f.payload!=expected_uuid.as_bytes() {Err(Error::Protocol)}
                else {check(ctx)}
            }),
        };
        if let Err(e) = &hello {
            shared.finish(Err(e.clone()));
        }
        // Both halves belong to this one task. Cleanup is published only
        // after the read future has ended and the whole transport is dropped.
        tokio::spawn(transport::drive(shared, codec, requests, output, cleaned));
        match hello {
            Ok(()) => Ok(driver),
            Err(error) => Err(InitError {
                error,
                driver: Some(Box::new(driver)),
            }),
        }
    }

    pub fn revoke(&self) {
        self.shared.finish(Err(Error::Closed));
    }

    pub async fn close(&self) -> Result<()> {
        self.revoke();
        self.wait_cleanup(&Context::until(Instant::now() + Duration::from_secs(1)))
            .await
    }

    pub async fn wait_cleanup(&self, ctx: &Context) -> Result<()> {
        let mut rx = self.cleanup.clone();
        tokio::select! {
            biased;
            result=rx.wait_for(Option::is_some)=>result.ok().and_then(|v|v.clone())
                .unwrap_or_else(||Err(Error::CloseUnconfirmed(Box::new(Error::Closed)))),
            err=interrupted(ctx)=>Err(Error::CloseUnconfirmed(Box::new(err))),
        }
    }

    pub fn exit_acknowledged(&self) -> bool {
        matches!(self.shared.finished(), Some(Ok(())))
    }

    pub fn active(&self) -> bool {
        matches!(*self.shared.state.borrow(), State::Ready(_))
            && check(&self.shared.lifetime).is_ok()
    }

    async fn write(&self, kind: Kind, id: Id, payload: Vec<u8>) -> Result<()> {
        check(&self.shared.lifetime)?;
        if self.shared.finished().is_some() {
            return Err(Error::Closed);
        }
        let (ack, response) = oneshot::channel();
        let request = Write {
            frame: Frame {
                kind,
                session: id,
                payload,
            },
            ack,
        };
        if self.writer.send(request).await.is_ok() && response.await.is_ok() {
            return Ok(());
        }
        Err(self
            .shared
            .finished()
            .and_then(Result::err)
            .unwrap_or(Error::Closed))
    }

    pub async fn open(&self, ctx: &Context, id: Id, rows: u16, cols: u16) -> Result<()> {
        check(ctx)?;
        let payload = size(rows, cols)?;
        if id == [0; 16] {
            return Err(Error::Protocol);
        }
        if !self.shared.state.send_if_modified(|s| {
            if !matches!(s, State::Idle) {
                return false;
            }
            *s = State::Starting(id);
            true
        }) {
            return Err(Error::Closed);
        }
        let mut pending = Pending(Some(self));
        let mut state = self.shared.state.subscribe();
        let result = tokio::select! {
            biased;
            err=interrupted(ctx)=>Err(err),
            result=async {
                self.write(Kind::Start,id,payload).await?;
                let _=state.wait_for(|s|matches!(s,State::Ready(_)|State::Finished(_))).await;
                check(ctx)?;
                check(&self.shared.lifetime)?;
                match &*state.borrow() {
                    State::Ready(_)=>Ok(()),
                    State::Finished(Err(err))=>Err(err.clone()),
                    _=>Err(Error::Closed),
                }
            }=>result,
        };
        if let Err(err) = &result {
            self.shared.finish(Err(err.clone()));
        }
        pending.0 = None;
        result
    }

    fn ready(&self) -> Result<Id> {
        match *self.shared.state.borrow() {
            State::Ready(id) => Ok(id),
            _ => Err(Error::Closed),
        }
    }

    pub async fn input(&self, data: &[u8]) -> Result<()> {
        if !(1..=MAX_PAYLOAD).contains(&data.len()) {
            return Err(Error::Protocol);
        }
        self.write(Kind::Input, self.ready()?, data.to_vec()).await
    }

    pub async fn resize(&self, rows: u16, cols: u16) -> Result<()> {
        let payload = size(rows, cols)?;
        self.write(Kind::Resize, self.ready()?, payload).await
    }

    /// A verified Exit drains earlier frames and then yields None. Once a
    /// terminal failure is known, even previously buffered bytes are withheld.
    pub async fn next(&self, ctx: &Context) -> Result<Option<Vec<u8>>> {
        check(ctx)?;
        tokio::select! {
            biased;
            err=interrupted(ctx)=>Err(err),
            result=async{
                let mut output=self.output.lock().await;
                let bytes=tokio::select! {
                    biased;
                    result=self.shared.done()=>{ result?; output.try_recv().ok() },
                    item=output.recv()=>item,
                };
                check(ctx)?;
                if let Some(result)=self.shared.finished() {
                    result?;
                } else {
                    check(&self.shared.lifetime)?;
                    if bytes.is_none() { return Err(Error::Closed); }
                }
                Ok(bytes)
            }=>result,
        }
    }

    pub async fn terminate(&self, ctx: &Context) -> Result<()> {
        if self.exit_acknowledged() {
            return Ok(());
        }
        self.shared.ending.send_replace(true);
        let pending = Pending(Some(self));
        let id = match *self.shared.state.borrow() {
            State::Ready(id) | State::Starting(id) => id,
            State::Finished(_) => return Err(Error::Closed),
            State::Idle => [0; 16],
        };
        if let Err(error) = self.write(Kind::Close, id, vec![]).await {
            if self.exit_acknowledged() {
                return Ok(());
            }
            return Err(error);
        }
        let result = tokio::select! {
            biased;
            result = self.shared.done() => result,
            err = interrupted(ctx) => Err(err),
        };
        if let Err(e) = &result {
            self.shared.finish(Err(e.clone()));
        }
        drop(pending);
        result
    }
}
