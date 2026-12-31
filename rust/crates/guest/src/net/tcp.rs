//! Single-use, caller-driven private TCP. No host sockets, threads or timers.
//! The owner supplies monotonic time, seed and an authorized route, drops
//! idle engines at expiry, and must fence every delivery against revocation.
use super::{
    MAX_FRAME_BYTES,
    routes::{TcpDirection, TcpRoute, TcpRoutes},
};
use smoltcp::{
    iface::{Config, Interface, SocketHandle, SocketSet},
    socket::tcp,
    time::Instant,
    wire::{HardwareAddress, IpCidr},
};
use std::{
    sync::atomic::{AtomicUsize, Ordering},
    time::Duration,
};
mod link;
#[cfg(test)]
mod tests;
const LIFETIME: Duration = Duration::from_secs(10);
static ACTIVE: AtomicUsize = AtomicUsize::new(0);

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    Config,
    Capacity,
    Closed,
    Frame,
    Budget,
    NotReady,
}

struct Slot;
impl Drop for Slot {
    fn drop(&mut self) {
        ACTIVE.fetch_sub(1, Ordering::Relaxed);
    }
}
struct Live {
    iface: Interface,
    sockets: SocketSet<'static>,
    id: SocketHandle,
    route: TcpRoute,
    routes: TcpRoutes,
    start: Duration,
    last: Duration,
    expires: Duration,
    frames: usize,
    bytes: usize,
    _slot: Slot,
}
impl Live {
    fn account(&mut self, len: usize) -> Result<(), Error> {
        if self.frames == 0 || len > MAX_FRAME_BYTES || len > self.bytes {
            return Err(Error::Budget);
        }
        self.frames -= 1;
        self.bytes -= len;
        Ok(())
    }
    fn socket(&mut self) -> &mut tcp::Socket<'static> {
        self.sockets.get_mut(self.id)
    }
    fn poll(&mut self, input: Option<&[u8]>) -> Result<Option<Vec<u8>>, Error> {
        let mut link = link::Link::default();
        if let Some(frame) = input {
            self.account(frame.len())?;
            self.routes
                .classify(TcpDirection::FromPeer, frame)
                .map_err(|_| Error::Frame)?;
            link.input = Some(&frame[14..]);
        }
        let now = Instant::from_micros((self.last - self.start).as_micros() as i64);
        self.iface.poll(now, &mut link, &mut self.sockets);
        if let Some(frame) = &mut link.output {
            self.account(frame.len())?;
            frame[..6].copy_from_slice(&self.route.peer_mac);
            frame[6..12].copy_from_slice(&self.route.local_mac);
            frame[12..14].copy_from_slice(&0x0800u16.to_be_bytes());
            self.routes
                .classify(TcpDirection::ToPeer, frame)
                .map_err(|_| Error::Closed)?;
        }
        Ok(link.output)
    }
}

pub struct Engine {
    live: Option<Live>,
}
impl Engine {
    /// Begin exactly one connection to a concrete peer. The trusted caller
    /// owns source-port uniqueness, including quarantine after close.
    pub fn dial(route: TcpRoute, now: Duration, seed: u64) -> Result<Self, Error> {
        let mut engine = Self::new(route, now, seed)?;
        let live = engine.at(now)?;
        live.sockets
            .get_mut::<tcp::Socket>(live.id)
            .connect(
                live.iface.context(),
                (route.peer_ip, route.peer_port),
                (route.local_ip, route.local_port),
            )
            .map_err(|_| Error::Config)?;
        Ok(engine)
    }
    fn new(route: TcpRoute, now: Duration, seed: u64) -> Result<Self, Error> {
        if route.any_peer_port || route.local_ip.is_link_local() {
            return Err(Error::Config);
        }
        let routes = TcpRoutes::new(&[route]).map_err(|_| Error::Config)?;
        ACTIVE
            .try_update(Ordering::Relaxed, Ordering::Relaxed, |n| {
                (n < 8).then_some(n + 1)
            })
            .map_err(|_| Error::Capacity)?;
        let slot = Slot;
        let mut config = Config::new(HardwareAddress::Ip);
        config.random_seed = seed;
        let mut iface = Interface::new(config, &mut link::Link::default(), Instant::ZERO);
        iface.update_ip_addrs(|ips| {
            ips.push(IpCidr::new(route.local_ip.into(), 32))
                .expect("one IPv4 address")
        });
        let mut sockets = SocketSet::new(vec![]);
        let buffer = || tcp::SocketBuffer::new(vec![0; 16384]);
        let id = sockets.add(tcp::Socket::new(buffer(), buffer()));
        Ok(Self {
            live: Some(Live {
                iface,
                sockets,
                id,
                route,
                routes,
                start: now,
                last: now,
                expires: now.saturating_add(LIFETIME),
                frames: 4096,
                bytes: 1 << 20,
                _slot: slot,
            }),
        })
    }
    /// Bind an earlier owner deadline. Repeated calls can only shorten it.
    /// Expired owners immediately lose the stack and its reservation.
    pub fn limit_until(&mut self, now: Duration, deadline: Duration) -> Result<(), Error> {
        let live = self.at(now)?;
        live.expires = live.expires.min(deadline);
        self.at(now).map(|_| ())
    }

    pub fn close(&mut self) {
        self.live = None;
    }
    fn at(&mut self, now: Duration) -> Result<&mut Live, Error> {
        let live = self.live.as_ref().ok_or(Error::Closed)?;
        if now < live.last || now >= live.expires {
            self.close();
            return Err(Error::Closed);
        }
        let live = self.live.as_mut().ok_or(Error::Closed)?;
        live.last = now;
        Ok(live)
    }
    /// Any returned frame is an observation, not permission to transmit.
    pub fn poll(&mut self, now: Duration, input: Option<&[u8]>) -> Result<Option<Vec<u8>>, Error> {
        let result = self.at(now)?.poll(input);
        if matches!(result, Err(Error::Closed | Error::Budget)) {
            self.close();
        }
        result
    }
    pub fn write(&mut self, now: Duration, data: &[u8]) -> Result<usize, Error> {
        self.at(now)?
            .socket()
            .send_slice(data)
            .map_err(|_| Error::NotReady)
    }
    pub fn read(&mut self, now: Duration, data: &mut [u8]) -> Result<usize, Error> {
        self.at(now)?
            .socket()
            .recv_slice(data)
            .map_err(|_| Error::NotReady)
    }
}
