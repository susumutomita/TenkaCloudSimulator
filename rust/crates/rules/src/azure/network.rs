//! Addresses, prefixes and ports of Azure network resources.
use core::{
    fmt,
    net::{IpAddr, Ipv4Addr, Ipv6Addr},
};

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct Prefix {
    pub address: IpAddr,
    pub bits: u8,
}

fn width(address: IpAddr) -> u8 {
    if address.is_ipv4() { 32 } else { 128 }
}

/// The address as a number that starts at the highest bit.
fn value(address: IpAddr) -> u128 {
    match address {
        IpAddr::V4(a) => u128::from(a.to_bits()) << 96,
        IpAddr::V6(a) => a.to_bits(),
    }
}

fn mask(bits: u8) -> u128 {
    u128::MAX.checked_shl(128 - u32::from(bits)).unwrap_or(0)
}

/// The address after this one, none after the last.
fn next(address: IpAddr) -> Option<IpAddr> {
    Some(match address {
        IpAddr::V4(a) => Ipv4Addr::from_bits(a.to_bits().checked_add(1)?).into(),
        IpAddr::V6(a) => Ipv6Addr::from_bits(a.to_bits().checked_add(1)?).into(),
    })
}

impl fmt::Display for Prefix {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}/{}", self.address, self.bits)
    }
}

impl Prefix {
    /// An address with a prefix length. The address may have host bits.
    pub fn parse(text: &str) -> Option<Self> {
        let (address, bits) = text.rsplit_once('/')?;
        let address: IpAddr = address.parse().ok()?;
        if bits.len() > 1 && !matches!(bits.as_bytes()[0], b'1'..=b'9') || bits.starts_with('+') {
            return None;
        }
        let bits = bits.parse().ok().filter(|b| *b <= width(address))?;
        Some(Self { address, bits })
    }

    /// The prefix of a network. IPv4 written as IPv6 would not be compared
    /// with the same IPv4 addresses, so it is none.
    pub fn network(text: &str) -> Option<Self> {
        Self::parse(text).filter(|p| {
            value(p.address) & !mask(p.bits) == 0
                && !matches!(p.address, IpAddr::V6(a) if a.to_ipv4_mapped().is_some())
        })
    }

    pub fn single(address: IpAddr) -> Self {
        Self {
            address,
            bits: width(address),
        }
    }

    pub fn contains(&self, address: IpAddr) -> bool {
        self.address.is_ipv4() == address.is_ipv4()
            && (value(self.address) ^ value(address)) & mask(self.bits) == 0
    }

    pub fn overlaps(&self, other: &Self) -> bool {
        self.contains(other.address) || other.contains(self.address)
    }

    pub fn is_ipv4(&self) -> bool {
        self.address.is_ipv4()
    }
}

/// The first two prefixes that share addresses.
pub fn overlapping(list: &[Prefix]) -> Option<(Prefix, Prefix)> {
    list.iter().enumerate().find_map(|(i, a)| {
        let b = list[i + 1..].iter().find(|b| a.overlaps(b))?;
        Some((*a, *b))
    })
}

/// Whether one of the outer prefixes has all addresses of the inner one.
pub fn contained(outer: &[Prefix], inner: Prefix) -> bool {
    outer
        .iter()
        .any(|o| o.bits <= inner.bits && o.contains(inner.address))
}

/// Whether an address is in a subnet and is not one of the first four or the
/// last, which Azure reserves.
pub fn assignable(subnet: &[Prefix], address: IpAddr) -> bool {
    let Some(prefix) = subnet.iter().find(|p| p.contains(address)) else {
        return false;
    };
    let mut reserved = Some(prefix.address);
    for _ in 0..4 {
        if reserved == Some(address) {
            return false;
        }
        reserved = reserved.and_then(next);
    }
    next(address).is_some_and(|after| prefix.contains(after))
}

/// An address of IPv6 may name a zone.
fn zoned(text: &str) -> Option<(IpAddr, &str)> {
    let (plain, zone) = match text.split_once('%') {
        Some((address, zone)) if address.contains(':') && !zone.is_empty() => (address, zone),
        _ => (text, ""),
    };
    Some((plain.parse().ok()?, zone))
}

/// Whether the text is an address, which may name a zone of IPv6.
pub fn is_address(text: &str) -> bool {
    zoned(text).is_some()
}

pub fn address_or_prefix(text: &str) -> bool {
    is_address(text) || Prefix::parse(text).is_some()
}

/// Whether the text is an address, a prefix, or a range such as
/// `10.2.0.0-10.2.0.31`.
pub fn address_text(text: &str) -> bool {
    let Some((low, high)) = text.split_once('-') else {
        return address_or_prefix(text);
    };
    match (zoned(low), zoned(high)) {
        (Some((low, from)), Some((high, to))) => {
            low.is_ipv4() == high.is_ipv4() && (value(low), from) <= (value(high), to)
        }
        _ => false,
    }
}

fn port(text: &str) -> Option<u16> {
    text.parse()
        .ok()
        .filter(|_| text.bytes().all(|b| b.is_ascii_digit()))
}

/// Whether the text is a port or a range such as `80-90`.
pub fn port_range(text: &str) -> bool {
    let (low, high) = text.split_once('-').unwrap_or((text, text));
    match (port(low), port(high)) {
        (Some(low), Some(high)) => low > 0 && high >= low,
        _ => false,
    }
}

/// Whether a text can be the name of a host. A name in a rule may have
/// wildcards.
pub fn host_name(text: &str, wildcards: bool) -> bool {
    (1..=253).contains(&text.len())
        && text.bytes().all(|b| {
            b.is_ascii_alphanumeric()
                || matches!(b, b'.' | b'-' | b'_')
                || wildcards && matches!(b, b'*' | b'?')
        })
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::{string::ToString, vec::Vec};

    #[test]
    fn prefixes_are_exact_and_reserved_addresses_stay_free() {
        for text in ["10.0.0.0/16", "::/0", "fd00::/8", "0.0.0.0/0"] {
            assert_eq!(Prefix::network(text).unwrap().to_string(), text);
        }
        for text in [
            "10.0.0.1/16",
            "10.0.0.0/33",
            "10.0.0.0/08",
            "10.0.0.0/+8",
            "::ffff:10.0.0.0/112",
            "10.0.0.0",
        ] {
            assert!(Prefix::network(text).is_none(), "{text}");
        }
        let subnet: Vec<Prefix> = ["10.0.0.0/29", "fd00::/126"]
            .map(|p| Prefix::network(p).unwrap())
            .into();
        for (address, free) in [
            ("10.0.0.3", false),
            ("10.0.0.4", true),
            ("10.0.0.6", true),
            ("10.0.0.7", false),
            ("10.0.1.4", false),
            ("fd00::3", false),
        ] {
            assert_eq!(assignable(&subnet, address.parse().unwrap()), free);
        }
        assert!(overlapping(&subnet).is_none());
        assert!(!contained(&subnet, Prefix::network("10.0.0.0/28").unwrap()));
    }

    #[test]
    fn names_of_hosts() {
        assert!(host_name("*.contoso.com", true) && !host_name("*.contoso.com", false));
        assert!(!host_name("", true) && !host_name("a/b", true));
        assert!(!host_name(&"a".repeat(254), false));
    }

    #[test]
    fn ranges_of_addresses_and_ports() {
        for text in [
            "10.0.0.1",
            "fe80::1%eth0",
            "10.0.0.1/8",
            "10.2.0.0-10.2.0.31",
            "fe80::1%a-fe80::1%b",
        ] {
            assert!(address_text(text), "{text}");
        }
        for text in ["10.2.0.9-10.2.0.1", "10.0.0.1-::1", "host", "1.2.3.4%a"] {
            assert!(!address_text(text), "{text}");
        }
        assert!(port_range("80") && port_range("80-90") && port_range("1-65535"));
        assert!(!port_range("0") && !port_range("90-80") && !port_range("+1") && !port_range("-"));
    }
}
