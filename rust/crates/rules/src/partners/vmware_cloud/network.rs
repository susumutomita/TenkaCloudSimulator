//! IPv4 networks of an SDDC and of the connected VPC.
use super::{Fault, invalid};
use alloc::format;
use core::{fmt, net::Ipv4Addr};

#[derive(Clone, Copy, Debug, PartialEq)]
pub struct Network {
    address: u32,
    bits: u8,
}

impl fmt::Display for Network {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}/{}", Ipv4Addr::from_bits(self.address), self.bits)
    }
}

const fn net(a: u8, b: u8, bits: u8) -> Network {
    Network {
        address: u32::from_be_bytes([a, b, 0, 0]),
        bits,
    }
}

const PRIVATE: [Network; 3] = [net(10, 0, 8), net(172, 16, 12), net(192, 168, 16)];
const RESERVED: [Network; 2] = [net(10, 0, 15), net(172, 31, 16)];

impl Network {
    /// An address with bits outside of its prefix is not a network.
    pub fn parse(text: &str) -> Option<Self> {
        let (address, bits) = text.split_once('/')?;
        if bits.is_empty()
            || !bits.bytes().all(|b| b.is_ascii_digit())
            || bits.len() > 1 && bits.starts_with('0')
        {
            return None;
        }
        let network = Self {
            address: address.parse::<Ipv4Addr>().ok()?.to_bits(),
            bits: bits.parse().ok().filter(|n| *n <= 32)?,
        };
        (network.address & !Self::mask(network.bits) == 0).then_some(network)
    }

    fn mask(bits: u8) -> u32 {
        u32::MAX.checked_shl(32 - u32::from(bits)).unwrap_or(0)
    }

    pub fn overlaps(self, other: Self) -> bool {
        let mask = Self::mask(self.bits.min(other.bits));
        self.address & mask == other.address & mask
    }

    /// The hosts that a management network of this size can address.
    pub fn hosts(self) -> Option<usize> {
        match self.bits {
            16 => Some(4091),
            20 => Some(251),
            23 => Some(27),
            _ => None,
        }
    }
}

/// A subnet of the AWS account has room for the addresses of an SDDC.
pub fn fits(cidr: &str) -> bool {
    Network::parse(cidr).is_some_and(|n| n.bits <= 26)
}

pub fn member(name: &str, text: &str) -> Result<Network, Fault> {
    Network::parse(text).ok_or_else(|| {
        invalid(format!(
            "The member {name} must be an IPv4 network such as 10.2.0.0/16."
        ))
    })
}

/// The network of vCenter Server, NSX and the hosts.
pub fn management(text: &str) -> Result<Network, Fault> {
    let network = member("vpc_cidr", text)?;
    let inside = PRIVATE
        .iter()
        .any(|p| p.bits <= network.bits && p.overlaps(network));
    if network.hosts().is_none() || !inside || RESERVED.iter().any(|r| r.overlaps(network)) {
        return Err(invalid(
            "The member vpc_cidr must be a private network (RFC 1918) of the size /16, /20 or /23, outside the reserved networks 10.0.0.0/15 and 172.31.0.0/16.",
        ));
    }
    Ok(network)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn networks_are_exact() {
        for wrong in [
            "",
            "10.0.0.0",
            "10.0.0.1/16",
            "10.0.0.0/33",
            "10.0.0.0/08",
            "10.0.0.0/+8",
            "010.0.0.0/8",
            "::/0",
        ] {
            assert_eq!(Network::parse(wrong), None, "{wrong}");
        }
        let all = Network::parse("0.0.0.0/0").unwrap();
        let one = Network::parse("10.2.0.0/16").unwrap();
        assert!(all.overlaps(one) && one.overlaps(all));
        assert!(!one.overlaps(Network::parse("10.3.0.0/16").unwrap()));
        assert!(fits("10.20.0.0/26") && !fits("10.20.2.0/27") && !fits("x"));
    }

    #[test]
    fn the_management_network_is_private_and_not_reserved() {
        for right in ["10.2.0.0/16", "172.16.0.0/20", "192.168.2.0/23"] {
            assert!(management(right).is_ok(), "{right}");
        }
        for wrong in [
            "10.0.0.0/16",
            "10.1.0.0/20",
            "172.31.0.0/20",
            "11.0.0.0/16",
            "10.2.0.0/17",
            "10.0.0.0/8",
            "172.32.0.0/16",
        ] {
            assert!(management(wrong).is_err(), "{wrong}");
        }
    }
}
