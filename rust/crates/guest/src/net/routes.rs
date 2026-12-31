//! Immutable classifier for a trusted list of private TCP routes. The
//! returned index is not a dispatch permit. Callers still own all physical,
//! lifecycle and policy checks. No endpoint or route is learned from a frame.
use super::packet::{PacketError, TcpPacket, parse_tcp_frame};
use std::{fmt, net::Ipv4Addr};

#[cfg(test)]
mod tests;

pub const MAX_TCP_ROUTES: usize = 8;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum RouteError {
    Config,
    NoMatch,
    Packet(PacketError),
}
impl fmt::Display for RouteError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Config => f.write_str("invalid or overlapping private TCP routes"),
            Self::NoMatch => f.write_str("no private TCP route matches frame"),
            Self::Packet(e) => e.fmt(f),
        }
    }
}
impl std::error::Error for RouteError {}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum TcpDirection {
    FromPeer,
    ToPeer,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct TcpRoute {
    pub local_ip: Ipv4Addr,
    pub peer_ip: Ipv4Addr,
    pub local_mac: [u8; 6],
    pub peer_mac: [u8; 6],
    pub local_port: u16,
    pub peer_port: u16,
    pub any_peer_port: bool,
}

// Go netip.Addr.IsGlobalUnicast includes RFC1918 and documentation ranges.
fn unicast(ip: Ipv4Addr) -> bool {
    !ip.is_unspecified() && !ip.is_loopback() && !ip.is_multicast() && !ip.is_broadcast()
}

impl TcpRoute {
    fn valid(&self) -> bool {
        let mac = |m: [u8; 6]| m != [0; 6] && m[0] & 1 == 0;
        unicast(self.local_ip)
            && unicast(self.peer_ip)
            && !self.peer_ip.is_link_local()
            && self.local_ip != self.peer_ip
            && mac(self.local_mac)
            && mac(self.peer_mac)
            && self.local_mac != self.peer_mac
            && self.local_port != 0
            && self.any_peer_port == (self.peer_port == 0)
    }
    fn overlaps(&self, other: &Self) -> bool {
        self.local_ip == other.local_ip
            && self.peer_ip == other.peer_ip
            && self.local_mac == other.local_mac
            && self.peer_mac == other.peer_mac
            && self.local_port == other.local_port
            && (self.any_peer_port || other.any_peer_port || self.peer_port == other.peer_port)
    }
    fn matches(&self, direction: TcpDirection, p: &TcpPacket) -> bool {
        let src = (p.source_ip, p.source_mac, p.source_port);
        let dst = (p.destination_ip, p.destination_mac, p.destination_port);
        let (local, peer) = match direction {
            TcpDirection::FromPeer => (dst, src),
            TcpDirection::ToPeer => (src, dst),
        };
        local == (self.local_ip, self.local_mac, self.local_port)
            && peer.0 == self.peer_ip
            && peer.1 == self.peer_mac
            && (self.any_peer_port || peer.2 == self.peer_port)
    }
}

pub struct TcpRoutes(Box<[TcpRoute]>);
impl TcpRoutes {
    pub fn new(routes: &[TcpRoute]) -> Result<Self, RouteError> {
        if !(1..=MAX_TCP_ROUTES).contains(&routes.len())
            || routes
                .iter()
                .enumerate()
                .any(|(i, r)| !r.valid() || routes[..i].iter().any(|other| r.overlaps(other)))
        {
            return Err(RouteError::Config);
        }
        Ok(Self(routes.into()))
    }
    pub fn classify(&self, direction: TcpDirection, frame: &[u8]) -> Result<usize, RouteError> {
        let packet = parse_tcp_frame(frame).map_err(RouteError::Packet)?;
        self.classify_packet(direction, &packet)
    }
    pub(super) fn classify_packet(
        &self,
        direction: TcpDirection,
        packet: &TcpPacket,
    ) -> Result<usize, RouteError> {
        self.0
            .iter()
            .position(|route| route.matches(direction, packet))
            .ok_or(RouteError::NoMatch)
    }
}
