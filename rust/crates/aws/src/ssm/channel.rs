//! In-memory data channel for an already authorized local Session Manager
//! client. The session owns Stream across reconnects. A connection borrows
//! it exclusively, so acknowledgement state cannot race a resumed channel.
mod frame;
pub mod opening;
mod payload;
#[cfg(test)]
mod tests;
use anyhow::{Context as _, Result, bail, ensure};
use frame::{ACK, CLOSED, INPUT, Message, OUTPUT};
use serde_json::json;
use std::time::Duration;
use tenka_sim_core::Host;
const INVALID: &str = "invalid data channel message";
const TEXT: u32 = 1;
const SIZE: u32 = 3;
const REQUEST: u32 = 5;
const RESPONSE: u32 = 6;
const COMPLETE: u32 = 7;
const MAX_PENDING: usize = 100;

#[derive(Default)]
pub struct Stream {
    greeted: bool,
    sent: i64,
    received: i64,
    pending: Vec<Vec<u8>>,
}
#[derive(PartialEq, Eq)]
enum Phase {
    Handshake,
    Resume,
    Confirming,
    Ready,
}
pub struct Connection<'a> {
    phase: Phase,
    stream: &'a mut Stream,
    resumed: bool,
    oldest: i64,
    last: i64,
    heard: bool,
    answer: Option<Vec<u8>>,
    started: Duration,
    active: Option<Duration>,
    backoff: Duration,
}
#[derive(Debug, PartialEq, Eq)]
pub enum Input {
    Text(Vec<u8>),
    Size(u16, u16),
}
#[derive(Default)]
pub struct Action {
    pub frames: Vec<Vec<u8>>,
    pub input: Option<Input>,
}
impl Stream {
    fn number(&mut self, host: &dyn Host, ty: u32, data: &[u8]) -> Result<()> {
        ensure!(self.pending.len() < MAX_PENDING, INVALID);
        let raw = Message::new(host, OUTPUT, self.sent, ty, data)?.encode()?;
        self.sent = self.sent.checked_add(1).context(INVALID)?;
        self.pending.push(raw);
        Ok(())
    }
    pub fn connect(&mut self, host: &dyn Host) -> Result<Connection<'_>> {
        let resumed = self.greeted;
        let started = host.elapsed();
        let oldest = (self.sent - self.pending.len() as i64).max(2);
        let heard = resumed && (self.received > 1 || self.sent > 3);
        ensure!(self.pending.len() < MAX_PENDING, INVALID);
        if !resumed && self.pending.is_empty() {
            let payload = json!({"AgentVersion":"","RequestedClientActions":[{"ActionType":"SessionType","ActionParameters":{"SessionType":"Standard_Stream","Properties":null}}]});
            self.number(host, REQUEST, &serde_json::to_vec(&payload)?)?;
        }
        Ok(Connection {
            stream: self,
            phase: if resumed {
                Phase::Resume
            } else {
                Phase::Handshake
            },
            resumed,
            oldest,
            last: 0,
            heard,
            answer: None,
            started,
            active: None,
            backoff: Duration::from_millis(200),
        })
    }
}
impl Connection<'_> {
    pub fn initial(&self) -> &[Vec<u8>] {
        &self.stream.pending
    }
    pub fn confirmed(&self) -> bool {
        self.phase == Phase::Ready
    }
    pub fn listening(&self) -> bool {
        self.heard
    }
    /// Whether [`Self::begin_resume`] can go on. The client drops output until
    /// it can show it.
    pub fn resumable(&self) -> bool {
        let owed = !self.stream.pending.is_empty() && self.stream.sent != self.oldest;
        self.phase == Phase::Resume && (self.heard || !owed)
    }
    /// Whether the client has not answered the greeting yet.
    pub fn greeting(&self) -> bool {
        self.phase == Phase::Handshake
    }
    /// Whether the client still has to confirm what was sent.
    pub fn confirming(&self) -> bool {
        self.phase == Phase::Confirming
    }
    pub fn begin_resume(&mut self, host: &dyn Host) -> Result<Vec<Vec<u8>>> {
        ensure!(self.phase == Phase::Resume, INVALID);
        if self.stream.pending.is_empty() || self.stream.sent == self.oldest {
            self.phase = Phase::Ready;
            return Ok(Vec::new());
        }
        ensure!(self.heard, INVALID);
        self.stream.number(host, TEXT, &[])?;
        let frames = self.stream.pending.clone();
        self.restart(host);
        Ok(frames)
    }
    fn restart(&mut self, host: &dyn Host) {
        self.phase = Phase::Confirming;
        self.confirm();
        self.started = host.elapsed();
        self.backoff = Duration::from_millis(200);
    }
    fn confirm(&mut self) {
        if self.phase == Phase::Confirming && self.last >= self.stream.sent {
            self.stream.pending.clear();
            self.phase = Phase::Ready;
        }
    }
    pub fn delay(&self) -> Duration {
        self.backoff
    }
    /// Called by the transport after delay(), while waiting for confirmation.
    pub fn retry(&mut self, host: &dyn Host) -> Result<&[Vec<u8>]> {
        ensure!(self.phase == Phase::Confirming, INVALID);
        let now = host.elapsed();
        let limit = Duration::from_secs(60);
        ensure!(
            now.saturating_sub(self.started) <= limit
                || self.active.is_some_and(|t| now.saturating_sub(t) <= limit),
            INVALID
        );
        self.backoff = (self.backoff * 2).min(Duration::from_secs(10));
        Ok(&self.stream.pending)
    }
    pub fn output(&mut self, host: &dyn Host, data: &[u8]) -> Result<Vec<u8>> {
        ensure!(self.stream.greeted && self.confirmed(), INVALID);
        self.stream.number(host, TEXT, data)?;
        let frame = self.stream.pending.last().unwrap().clone();
        self.restart(host);
        Ok(frame)
    }
    /// A dropped connection before this point leaves its input unconfirmed.
    pub fn handled(&mut self) -> Option<Vec<u8>> {
        let answer = self.answer.take()?;
        self.stream.received += 1;
        Some(answer)
    }
    pub fn receive(&mut self, host: &dyn Host, raw: &[u8]) -> Result<Action> {
        let m = Message::decode(raw)?;
        let mut action = Action::default();
        if m.kind == ACK {
            let seq = payload::ack(&m.payload)?;
            if self.resumed && seq == self.oldest {
                self.heard = true
            }
            self.last = self.last.max(seq.wrapping_add(1));
            self.confirm();
            return Ok(action);
        }
        ensure!(m.kind == INPUT && m.sequence >= 0, INVALID);
        self.active = Some(host.elapsed());
        if m.sequence < self.stream.received {
            action.frames.push(m.acknowledgement(host)?);
            return Ok(action);
        }
        if m.sequence > self.stream.received {
            return Ok(action);
        }
        ensure!(
            self.answer.is_none() && self.stream.received < i64::MAX,
            INVALID
        );
        let answer = m.acknowledgement(host)?;
        if !self.stream.greeted {
            ensure!(m.payload_type == RESPONSE, INVALID);
            payload::handshake(&m.payload)?;
            let elapsed = host.elapsed().saturating_sub(self.started).as_nanos() as u64;
            let complete = json!({"HandshakeTimeToComplete":elapsed,"CustomerMessage":""});
            let packet = Message::new(
                host,
                OUTPUT,
                self.stream.sent,
                COMPLETE,
                &serde_json::to_vec(&complete)?,
            )?
            .encode()?;
            self.stream.pending = vec![packet.clone()];
            self.stream.sent += 1;
            self.stream.greeted = true;
            self.stream.received += 1;
            self.restart(host);
            action.frames = vec![answer, packet];
            return Ok(action);
        }
        self.heard = true;
        action.input = Some(match m.payload_type {
            TEXT => Input::Text(m.payload),
            SIZE => payload::size(&m.payload)?,
            _ => bail!(INVALID),
        });
        self.answer = Some(answer);
        Ok(action)
    }
    pub fn ended(&self, host: &dyn Host, id: &str) -> Result<Vec<u8>> {
        let mut m = Message::new(host, CLOSED, 0, 0, &[])?;
        m.payload=crate::shared::wire::encode(&json!({"MessageId":m.id(),"CreatedDate":host.unix_millis().to_string(),"DestinationId":"","SessionId":id,"MessageType":CLOSED,"SchemaVersion":1,"Output":""})).into_bytes();
        m.encode()
    }
}
