//! Bounded, owned observations only. Parsing never authorizes delivery.
use super::frame::MAX_FRAME_BYTES;
use std::{fmt, net::Ipv4Addr};
#[cfg(test)]
mod tests;
#[cfg(test)]
pub(crate) use tests::test_frame;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct PacketError;
impl fmt::Display for PacketError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("malformed or unsupported guest TCP packet")
    }
}
impl std::error::Error for PacketError {}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct TcpPacket {
    pub source_mac: [u8; 6],
    pub destination_mac: [u8; 6],
    pub source_ip: Ipv4Addr,
    pub destination_ip: Ipv4Addr,
    pub source_port: u16,
    pub destination_port: u16,
    pub sequence: u32,
    pub acknowledgment: u32,
    pub flags: u8,
    pub window: u16,
    pub payload_length: usize,
}

fn word(b: &[u8]) -> u16 {
    u16::from_be_bytes([b[0], b[1]])
}
fn sum(b: &[u8]) -> u32 {
    b.chunks(2)
        .map(|p| (u32::from(p[0]) << 8) + u32::from(p.get(1).copied().unwrap_or(0)))
        .sum()
}
fn valid_sum(mut total: u32) -> bool {
    while total > 0xffff {
        total = (total & 0xffff) + (total >> 16);
    }
    total == 0xffff
}
fn valid_options(mut bytes: &[u8], flags: u8) -> bool {
    let mut seen = [false; 9];
    let syn = flags & 2 != 0;
    while let Some(&kind) = bytes.first() {
        if kind == 0 {
            return bytes.iter().all(|&x| x == 0);
        }
        if kind == 1 {
            bytes = &bytes[1..];
            continue;
        }
        let Some(&length) = bytes.get(1) else {
            return false;
        };
        let len = usize::from(length);
        if len > bytes.len()
            || usize::from(kind) >= seen.len()
            || std::mem::replace(&mut seen[usize::from(kind)], true)
        {
            return false;
        }
        let valid = match kind {
            2 => len == 4 && syn && word(&bytes[2..]) != 0,
            3 => len == 3 && syn && bytes[2] <= 14,
            4 => len == 2 && syn,
            5 => !syn && flags & 16 != 0 && matches!(len, 10 | 18 | 26 | 34),
            8 => len == 10,
            _ => false,
        };
        if !valid {
            return false;
        }
        bytes = &bytes[len..];
    }
    true
}

pub fn parse_tcp_frame(frame: &[u8]) -> Result<TcpPacket, PacketError> {
    if !(54..=MAX_FRAME_BYTES).contains(&frame.len()) || word(&frame[12..]) != 0x0800 {
        return Err(PacketError);
    }
    let ip = &frame[14..];
    let total = usize::from(word(&ip[2..]));
    if ip[0] != 0x45
        || ip[9] != 6
        || ip[8] == 0
        || !(40..=ip.len()).contains(&total)
        || word(&ip[6..]) & 0xbfff != 0
        || !valid_sum(sum(&ip[..20]))
    {
        return Err(PacketError);
    }
    let tcp = &ip[20..total];
    let header = usize::from(tcp[12] >> 4) * 4;
    let source_port = word(tcp);
    let destination_port = word(&tcp[2..]);
    let flags = tcp[13];
    if !(20..=tcp.len()).contains(&header)
        || tcp[12] & 15 != 0
        || source_port == 0
        || destination_port == 0
        || !valid_sum(sum(&ip[12..20]) + 6 + tcp.len() as u32 + sum(tcp))
        || !valid_options(&tcp[20..header], flags)
    {
        return Err(PacketError);
    }
    Ok(TcpPacket {
        source_mac: frame[6..12].try_into().map_err(|_| PacketError)?,
        destination_mac: frame[..6].try_into().map_err(|_| PacketError)?,
        source_ip: Ipv4Addr::new(ip[12], ip[13], ip[14], ip[15]),
        destination_ip: Ipv4Addr::new(ip[16], ip[17], ip[18], ip[19]),
        source_port,
        destination_port,
        sequence: u32::from_be_bytes(tcp[4..8].try_into().map_err(|_| PacketError)?),
        acknowledgment: u32::from_be_bytes(tcp[8..12].try_into().map_err(|_| PacketError)?),
        flags,
        window: word(&tcp[14..]),
        payload_length: tcp.len() - header,
    })
}
