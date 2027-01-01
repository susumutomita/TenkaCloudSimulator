//! TCP of one private guest NIC: our connections to the guest's services, and
//! the guest's connections to one passive service. No host sockets, threads or
//! timers. The owner supplies time and authorized routes, and must fence every
//! frame in both directions. Frames without a place here are dropped.
use super::{
    MAX_FRAME_BYTES,
    arp::Responder,
    packet::parse_tcp_frame,
    routes::{TcpDirection, TcpRoute, TcpRoutes},
    sessions::ProbeNic,
};
use smoltcp::{
    iface::{Config, Interface, SocketHandle, SocketSet},
    socket::tcp,
    time::Instant,
    wire::{HardwareAddress, IpCidr},
};
use std::{
    collections::{BTreeMap, VecDeque},
    task::{Poll, Waker},
    time::Duration,
};
mod connection;
mod link;
#[cfg(test)]
pub(crate) mod tests;
use connection::Connection;

pub const MAX_ACCEPTED: usize = 8;
/// Accepted connections together with the closed ones that TCP still holds.
const MAX_KNOWN: usize = 256;
/// One exchange that we opened, in both directions.
const EXCHANGE: (usize, usize) = (4096, 1 << 20);
/// Everything on the NIC, and the part of the passive service, per minute.
const NIC: (usize, usize) = (65536, 64 << 20);
const SERVICE: (usize, usize) = (24576, 24 << 20);
const WINDOW: Duration = Duration::from_secs(60);
const MAX_REPLIES: usize = 64;
const BUFFER: usize = 16384;
const SYN: u8 = 2;
const RST: u8 = 4;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Error {
    Config,
    Closed,
    Refused,
    Reset,
    Expired,
    Budget,
}
impl std::error::Error for Error {}
impl std::fmt::Display for Error {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(match self {
            Self::Config => "invalid private TCP binding",
            Self::Closed => "private TCP connection closed",
            Self::Refused => "private TCP peer refused connection",
            Self::Reset => "private TCP connection reset by peer",
            Self::Expired => "private TCP connection expired",
            Self::Budget => "private TCP exchange budget exhausted",
        })
    }
}

/// The caller never dials from a local port again while the guest may still
/// know it.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
enum Port {
    Dialed(u16),
    Accepted(u16),
}
/// One connection, and never a later one on the same port: who keeps it beyond
/// the end finds nothing.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Id {
    port: Port,
    generation: u64,
}

struct Budget {
    limit: (usize, usize),
    left: (usize, usize),
    since: Duration,
}
impl Budget {
    fn new(limit: (usize, usize), now: Duration) -> Self {
        Self {
            limit,
            left: limit,
            since: now,
        }
    }
    fn spend(&mut self, now: Duration, n: usize) -> bool {
        if now >= self.since + WINDOW {
            *self = Self::new(self.limit, now);
        }
        take(&mut self.left, n)
    }
}
fn take(left: &mut (usize, usize), n: usize) -> bool {
    if left.0 == 0 || left.1 < n {
        return false;
    }
    *left = (left.0 - 1, left.1 - n);
    true
}

pub struct Stack {
    iface: Interface,
    sockets: SocketSet<'static>,
    connections: BTreeMap<Port, Connection>,
    generations: u64,
    replies: VecDeque<Vec<u8>>,
    nic: ProbeNic,
    passive: TcpRoute,
    routes: TcpRoutes,
    arp: Option<Responder>,
    traffic: Budget,
    service: Budget,
    acceptor: Option<Waker>,
    closed: bool,
}
impl Stack {
    pub fn new(
        nic: ProbeNic,
        passive: TcpRoute,
        arp: Option<Responder>,
        now: Duration,
        seed: u64,
    ) -> Result<Self, Error> {
        let routes = TcpRoutes::new(&[passive]).map_err(|_| Error::Config)?;
        if !passive.any_peer_port
            || (passive.peer_ip, passive.peer_mac, passive.local_mac)
                != (nic.peer_ip, nic.peer_mac, nic.local_mac)
        {
            return Err(Error::Config);
        }
        let mut config = Config::new(HardwareAddress::Ip);
        config.random_seed = seed;
        let mut iface = Interface::new(config, &mut link::Link::default(), clock(now));
        iface.update_ip_addrs(|ips| {
            for ip in [nic.local_ip, passive.local_ip] {
                let ip = IpCidr::new(ip.into(), 32);
                if !ips.contains(&ip) {
                    ips.push(ip).expect("two IPv4 addresses");
                }
            }
        });
        Ok(Self {
            iface,
            sockets: SocketSet::new(vec![]),
            connections: BTreeMap::new(),
            generations: 0,
            replies: VecDeque::new(),
            nic,
            passive,
            routes,
            arp,
            traffic: Budget::new(NIC, now),
            service: Budget::new(SERVICE, now),
            acceptor: None,
            closed: false,
        })
    }

    /// Open one connection to a service of the guest. It ends at the given time
    /// even if it is in use.
    pub fn dial(&mut self, route: TcpRoute, expires: Duration) -> Result<Id, Error> {
        let port = Port::Dialed(route.local_port);
        let n = &self.nic;
        if self.closed {
            return Err(Error::Closed);
        }
        if (
            route.local_ip,
            route.peer_ip,
            route.local_mac,
            route.peer_mac,
        ) != (n.local_ip, n.peer_ip, n.local_mac, n.peer_mac)
            || route.any_peer_port
            || !n.service_ports.contains(&route.peer_port)
            || self.connections.contains_key(&port)
        {
            return Err(Error::Config);
        }
        let mut socket = connection::socket();
        socket
            .connect(
                self.iface.context(),
                (route.peer_ip, route.peer_port),
                (route.local_ip, route.local_port),
            )
            .map_err(|_| Error::Config)?;
        let socket = self.sockets.add(socket);
        let c = Connection::dialed(socket, route.peer_port, expires);
        Ok(self.know(port, c))
    }
    fn know(&mut self, port: Port, mut c: Connection) -> Id {
        self.generations += 1;
        c.generation = self.generations;
        self.connections.insert(port, c);
        Id {
            port,
            generation: self.generations,
        }
    }
    fn holds(&mut self, id: Id) -> Option<&mut Connection> {
        self.connections
            .get_mut(&id.port)
            .filter(|c| c.generation == id.generation)
    }

    /// Whether a frame of the guest can have an effect here. Everything else is
    /// for nobody, and the caller drops it before it asks for authority.
    pub fn claims(&self, frame: &[u8]) -> bool {
        if frame.get(12..14) == Some(&[8, 6]) {
            return self.arp.as_ref().is_some_and(|a| a.reply(frame).is_ok());
        }
        let Ok(p) = parse_tcp_frame(frame) else {
            return false;
        };
        if self.routes.classify(TcpDirection::FromPeer, frame).is_ok() {
            return p.flags & RST == 0
                || self
                    .connections
                    .contains_key(&Port::Accepted(p.source_port));
        }
        let n = &self.nic;
        (
            p.source_ip,
            p.source_mac,
            p.destination_ip,
            p.destination_mac,
        ) == (n.peer_ip, n.peer_mac, n.local_ip, n.local_mac)
            && self
                .connections
                .get(&Port::Dialed(p.destination_port))
                .is_some_and(|c| c.peer_port == p.source_port)
    }

    pub fn receive(&mut self, now: Duration, frame: &[u8]) {
        if self.closed || !self.claims(frame) || !self.traffic.spend(now, frame.len()) {
            return;
        }
        if let Some(Ok(reply)) = self.arp.as_ref().map(|a| a.reply(frame)) {
            self.reply(reply.to_vec());
            return;
        }
        let Ok(p) = parse_tcp_frame(frame) else {
            return;
        };
        if self.routes.classify(TcpDirection::FromPeer, frame).is_err() {
            self.charge(Port::Dialed(p.destination_port), frame.len());
            self.feed(now, frame);
            return;
        }
        if !self.service.spend(now, frame.len()) {
            return;
        }
        let port = Port::Accepted(p.source_port);
        if p.flags & SYN != 0 {
            if p.flags != SYN || p.payload_length != 0 {
                return;
            }
            let admitted = match self.connections.get(&port).map(|c| c.sequence) {
                Some(known) => known == p.sequence,
                None => self.listen(p.source_port, p.sequence),
            };
            if !admitted {
                return;
            }
        }
        self.feed(now, frame);
        if let Some(c) = self.connections.get(&port)
            && !c.taken
            && let Some(waker) = self.acceptor.take()
        {
            waker.wake();
        }
    }

    // A SYN beyond the limits is lost, as with a full backlog. The guest's TCP
    // repeats it.
    fn listen(&mut self, port: u16, sequence: u32) -> bool {
        let known = self
            .connections
            .iter()
            .filter(|(port, _)| matches!(port, Port::Accepted(_)))
            .map(|(_, c)| c);
        let (mut open, mut all) = (0, 0);
        for c in known {
            all += 1;
            open += usize::from(!c.released);
        }
        if open >= MAX_ACCEPTED || all >= MAX_KNOWN {
            return false;
        }
        let mut socket = connection::socket();
        if socket
            .listen((self.passive.local_ip, self.passive.local_port))
            .is_err()
        {
            return false;
        }
        let socket = self.sockets.add(socket);
        let c = Connection::accepted(socket, port, sequence);
        self.know(Port::Accepted(port), c);
        true
    }

    fn feed(&mut self, now: Duration, frame: &[u8]) {
        let mut link = link::Link {
            input: Some(&frame[14..]),
            output: None,
        };
        self.iface
            .poll_ingress_single(clock(now), &mut link, &mut self.sockets);
        if let Some(out) = link.output {
            self.reply(out);
        }
    }
    fn reply(&mut self, frame: Vec<u8>) {
        if self.replies.len() < MAX_REPLIES {
            self.replies.push_back(frame);
        }
    }
    fn charge(&mut self, port: Port, n: usize) {
        if let Some(c) = self.connections.get_mut(&port)
            && let Some(left) = &mut c.left
            && !take(left, n)
        {
            c.end(Error::Budget, self.sockets.get_mut(c.socket));
        }
    }

    /// The next frame for the guest. It is an observation, not permission to
    /// transmit. Call again until there is none.
    pub fn poll(&mut self, now: Duration) -> Option<Vec<u8>> {
        self.sweep(now);
        loop {
            let mut frame = self.replies.pop_front().or_else(|| self.egress(now))?;
            if frame[12..14] == [8, 6] {
                if self.traffic.spend(now, frame.len()) {
                    return Some(frame);
                }
                continue;
            }
            frame[..6].copy_from_slice(&self.nic.peer_mac);
            frame[6..12].copy_from_slice(&self.nic.local_mac);
            frame[12..14].copy_from_slice(&0x0800u16.to_be_bytes());
            let passive = self.routes.classify(TcpDirection::ToPeer, &frame).is_ok();
            if let Ok(p) = parse_tcp_frame(&frame) {
                if !passive && p.flags & RST == 0 {
                    self.charge(Port::Dialed(p.source_port), frame.len());
                }
                if self.traffic.spend(now, frame.len())
                    && (!passive || self.service.spend(now, frame.len()))
                {
                    return Some(frame);
                }
            }
        }
    }
    fn egress(&mut self, now: Duration) -> Option<Vec<u8>> {
        let mut link = link::Link::default();
        self.iface
            .poll_egress(clock(now), &mut link, &mut self.sockets);
        link.output
    }

    fn sweep(&mut self, now: Duration) {
        let sockets = &mut self.sockets;
        self.connections.retain(|_, c| {
            if c.expires.is_some_and(|t| now >= t) {
                c.end(Error::Expired, sockets.get_mut(c.socket));
            }
            if c.retired(now, sockets.get_mut(c.socket)) {
                sockets.remove(c.socket);
                for waker in c.gone.drain(..) {
                    waker.wake();
                }
                return false;
            }
            true
        });
    }

    /// When to call `poll` again although no frame came and nobody used a
    /// connection. None says that only such an event can give new work.
    pub fn poll_at(&mut self, now: Duration) -> Option<Duration> {
        if !self.replies.is_empty() {
            return Some(now);
        }
        let stack = self
            .iface
            .poll_at(clock(now), &self.sockets)
            .map(|t| Duration::from_micros(t.total_micros().max(0) as u64));
        let own = self.connections.values().filter_map(Connection::wake_at);
        stack.into_iter().chain(own).min()
    }

    fn get(&mut self, id: Id) -> Result<(&mut Connection, &mut tcp::Socket<'static>), Error> {
        let c = self
            .connections
            .get_mut(&id.port)
            .filter(|c| c.generation == id.generation)
            .ok_or(Error::Closed)?;
        if let Some(e) = c.ended {
            return Err(e);
        }
        let socket = self.sockets.get_mut(c.socket);
        Ok((c, socket))
    }

    /// The next connection of the guest to the passive service, or None after
    /// `shutdown`.
    pub fn accept(&mut self, waker: &Waker) -> Poll<Option<Id>> {
        if self.closed {
            return Poll::Ready(None);
        }
        for (port, c) in &mut self.connections {
            if !c.taken && self.sockets.get::<tcp::Socket>(c.socket).may_send() {
                c.taken = true;
                return Poll::Ready(Some(Id {
                    port: *port,
                    generation: c.generation,
                }));
            }
        }
        self.acceptor = Some(waker.clone());
        Poll::Pending
    }
    pub fn connected(&mut self, id: Id, waker: &Waker) -> Poll<Result<(), Error>> {
        let (_, socket) = self.get(id)?;
        match socket.state() {
            tcp::State::SynSent => {
                socket.register_send_waker(waker);
                Poll::Pending
            }
            tcp::State::Closed => Poll::Ready(Err(Error::Refused)),
            _ => Poll::Ready(Ok(())),
        }
    }
    pub fn read(&mut self, id: Id, data: &mut [u8], waker: &Waker) -> Poll<Result<usize, Error>> {
        let (_, socket) = self.get(id)?;
        match socket.recv_slice(data) {
            Ok(0) if !data.is_empty() => {
                socket.register_recv_waker(waker);
                Poll::Pending
            }
            Ok(n) => Poll::Ready(Ok(n)),
            Err(tcp::RecvError::Finished) => Poll::Ready(Ok(0)),
            Err(tcp::RecvError::InvalidState) => Poll::Ready(Err(Error::Reset)),
        }
    }
    pub fn write(&mut self, id: Id, data: &[u8], waker: &Waker) -> Poll<Result<usize, Error>> {
        let (_, socket) = self.get(id)?;
        match socket.send_slice(data) {
            Ok(0) if !data.is_empty() => {
                socket.register_send_waker(waker);
                Poll::Pending
            }
            Ok(n) => Poll::Ready(Ok(n)),
            Err(tcp::SendError::InvalidState) => Poll::Ready(Err(Error::Reset)),
        }
    }
    /// Send nothing more. What the guest still sends can be read.
    pub fn finish(&mut self, id: Id) {
        if let Ok((_, socket)) = self.get(id) {
            socket.close();
        }
    }
    /// The holder is done with the connection. TCP still closes it in order.
    pub fn release(&mut self, id: Id) {
        if let Some(c) = self.holds(id) {
            c.released = true;
            let socket = c.socket;
            self.sockets.get_mut::<tcp::Socket>(socket).close();
        }
    }
    /// Ready once no frame of the connection can follow.
    pub fn gone(&mut self, id: Id, waker: &Waker) -> Poll<()> {
        let closed = self.closed;
        match self.holds(id) {
            Some(c) if !closed => {
                if !c.gone.iter().any(|w| w.will_wake(waker)) {
                    c.gone.push(waker.clone());
                }
                Poll::Pending
            }
            _ => Poll::Ready(()),
        }
    }
    /// For a service whose answers must not pass a number of hosts, such as the
    /// guest's own containers. It holds for every later frame.
    pub fn set_hop_limit(&mut self, id: Id, hops: u8) {
        if let Ok((_, socket)) = self.get(id) {
            socket.set_hop_limit((hops != 0).then_some(hops));
        }
    }
    /// End everything. Every waiting caller wakes up.
    pub fn shutdown(&mut self) {
        self.closed = true;
        self.replies.clear();
        for c in self.connections.values_mut() {
            c.end(Error::Closed, self.sockets.get_mut(c.socket));
            for waker in c.gone.drain(..) {
                waker.wake();
            }
        }
        if let Some(waker) = self.acceptor.take() {
            waker.wake();
        }
    }
    pub fn dialed(&self) -> usize {
        self.connections
            .iter()
            .filter(|(port, c)| matches!(port, Port::Dialed(_)) && !c.released)
            .count()
    }
}

fn clock(now: Duration) -> Instant {
    Instant::from_micros(now.as_micros() as i64)
}
