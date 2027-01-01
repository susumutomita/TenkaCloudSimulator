//! Immutable private guest binding. No neighbor discovery, forwarding or I/O.
//! The attachment owner checks lifetime and traffic limits before dispatch.
use std::net::{IpAddr, Ipv4Addr};

#[cfg(test)]
mod tests;

const REQUEST_BYTES: usize = 42;
const REPLY_BYTES: usize = 60;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Error {
    Config,
    Request,
}

impl std::error::Error for Error {}

impl std::fmt::Display for Error {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(match self {
            Self::Config => "invalid private guest ARP binding",
            Self::Request => "malformed or unauthorized private guest ARP request",
        })
    }
}

/// Supplied by the trusted NIC owner, never learned from the request.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Config {
    pub guest_ip: IpAddr,
    pub gateway_ip: IpAddr,
    pub guest_mac: [u8; 6],
    pub gateway_mac: [u8; 6],
}

/// Construction establishes a single valid binding. There is no uninitialized
/// responder. Every caller receives an independent copy of the trusted bytes.
pub struct Responder {
    reply: [u8; REPLY_BYTES],
}

fn unicast(ip: IpAddr) -> Result<Ipv4Addr, Error> {
    let IpAddr::V4(ip) = ip else {
        return Err(Error::Config);
    };
    if ip.is_unspecified()
        || ip.is_broadcast()
        || ip.is_loopback()
        || ip.is_multicast()
        || ip.is_link_local()
    {
        return Err(Error::Config);
    }
    Ok(ip)
}

impl Responder {
    pub fn new(config: Config) -> Result<Self, Error> {
        let guest = unicast(config.guest_ip)?;
        let gateway = unicast(config.gateway_ip)?;
        let valid = |mac: [u8; 6]| mac != [0; 6] && mac[0] & 1 == 0;
        if guest == gateway
            || !valid(config.guest_mac)
            || !valid(config.gateway_mac)
            || config.guest_mac == config.gateway_mac
        {
            return Err(Error::Config);
        }
        let mut reply = [0; REPLY_BYTES];
        reply[..6].copy_from_slice(&config.guest_mac);
        reply[6..12].copy_from_slice(&config.gateway_mac);
        // Untagged Ethernet, IPv4, six-byte hardware addresses, ARP reply.
        reply[12..22].copy_from_slice(&[8, 6, 0, 1, 8, 0, 6, 4, 0, 2]);
        reply[22..28].copy_from_slice(&config.gateway_mac);
        reply[28..32].copy_from_slice(&gateway.octets());
        reply[32..38].copy_from_slice(&config.guest_mac);
        reply[38..42].copy_from_slice(&guest.octets());
        Ok(Self { reply })
    }

    /// Accept only the fixed guest's initial lookup or directed refresh.
    pub fn reply(&self, frame: &[u8]) -> Result<[u8; REPLY_BYTES], Error> {
        if !(REQUEST_BYTES..=REPLY_BYTES).contains(&frame.len())
            || frame[REQUEST_BYTES..].iter().any(|&b| b != 0)
        {
            return Err(Error::Request);
        }
        let guest_mac = &self.reply[..6];
        let gateway_mac = &self.reply[6..12];
        let guest_ip = &self.reply[38..42];
        let gateway_ip = &self.reply[28..32];
        if (frame[..6] != [255; 6] && &frame[..6] != gateway_mac)
            || &frame[6..12] != guest_mac
            || frame[12..22] != [8, 6, 0, 1, 8, 0, 6, 4, 0, 1]
            || &frame[22..28] != guest_mac
            || &frame[28..32] != guest_ip
            || (frame[32..38] != [0; 6] && &frame[32..38] != gateway_mac)
            || &frame[38..42] != gateway_ip
        {
            return Err(Error::Request);
        }
        Ok(self.reply)
    }

    pub fn matches_reply(&self, frame: &[u8]) -> bool {
        frame == self.reply
    }
}
