//! What one connection needs beyond its TCP state: who holds it, how much it
//! may still carry and when its port becomes free.
use super::*;

/// Both ends are in order and in memory, so nothing old is under way for long.
const TIME_WAIT: Duration = Duration::from_secs(1);
/// A guest that never closes its own half must still give the port back.
const LINGER: Duration = Duration::from_secs(5);
/// Without an answer TCP itself gives up after this time.
const SILENCE: Duration = Duration::from_secs(30);

pub(super) struct Connection {
    pub socket: SocketHandle,
    pub generation: u64,
    pub peer_port: u16,
    pub sequence: u32,
    pub taken: bool,
    pub released: bool,
    pub expires: Option<Duration>,
    pub left: Option<(usize, usize)>,
    pub ended: Option<Error>,
    pub gone: Vec<Waker>,
    closing: Option<(tcp::State, Duration)>,
}
impl Connection {
    pub fn dialed(socket: SocketHandle, peer_port: u16, expires: Duration) -> Self {
        Self {
            taken: true,
            expires: Some(expires),
            left: Some(EXCHANGE),
            ..Self::accepted(socket, peer_port, 0)
        }
    }
    pub fn accepted(socket: SocketHandle, peer_port: u16, sequence: u32) -> Self {
        Self {
            socket,
            generation: 0,
            peer_port,
            sequence,
            taken: false,
            released: false,
            expires: None,
            left: None,
            ended: None,
            gone: Vec::new(),
            closing: None,
        }
    }
    /// Keep the first reason. The stack tells the guest with one reset.
    pub fn end(&mut self, error: Error, socket: &mut tcp::Socket<'_>) {
        if self.ended.is_none() {
            self.ended = Some(error);
            socket.abort();
        }
    }
    /// Whether the port is free again.
    pub fn retired(&mut self, now: Duration, socket: &mut tcp::Socket<'_>) -> bool {
        let state = socket.state();
        // A guest can give up before the service took its connection.
        if !self.taken && state == tcp::State::Closed {
            self.released = true;
        }
        if !self.released {
            return false;
        }
        if state == tcp::State::Closed {
            // An abort keeps the remote address until its reset is sent.
            return socket.remote_endpoint().is_none();
        }
        if self.closing.is_none_or(|(s, _)| s != state) {
            self.closing = match state {
                tcp::State::TimeWait => Some((state, now + TIME_WAIT)),
                tcp::State::FinWait2 => Some((state, now + LINGER)),
                _ => None,
            };
        }
        match self.closing {
            Some((tcp::State::TimeWait, until)) if now >= until => true,
            Some((_, until)) if now >= until => {
                self.end(Error::Expired, socket);
                false
            }
            _ => false,
        }
    }
    pub fn wake_at(&self) -> Option<Duration> {
        let expires = self.expires.filter(|_| self.ended.is_none());
        let closing = self.closing.map(|(_, t)| t);
        expires.into_iter().chain(closing).min()
    }
}

pub(super) fn socket() -> tcp::Socket<'static> {
    let buffer = || tcp::SocketBuffer::new(vec![0; BUFFER]);
    let mut socket = tcp::Socket::new(buffer(), buffer());
    socket.set_nagle_enabled(false);
    socket.set_timeout(Some(SILENCE.into()));
    socket
}
