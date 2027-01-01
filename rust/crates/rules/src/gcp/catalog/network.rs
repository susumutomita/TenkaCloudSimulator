//! Address ranges of the reviewed Google Cloud APIs.
use core::{
    cmp::Ordering,
    fmt,
    net::{IpAddr, Ipv4Addr},
};

/// A CIDR range. Bits outside of the prefix are kept, as a caller may have to
/// refuse them: see `masked`.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct Range {
    pub address: IpAddr,
    pub bits: u8,
}

impl fmt::Display for Range {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}/{}", self.address, self.bits)
    }
}

/// The address at the top of 128 bits, so that both families compare alike.
fn top(address: IpAddr) -> u128 {
    match address {
        IpAddr::V4(a) => u128::from(a.to_bits()) << 96,
        IpAddr::V6(a) => a.to_bits(),
    }
}

fn prefix(address: IpAddr, bits: u8) -> u128 {
    top(address) & u128::MAX.checked_shl(128 - u32::from(bits)).unwrap_or(0)
}

impl Range {
    pub fn parse(text: &str) -> Option<Self> {
        let (address, bits) = text.split_once('/')?;
        let address: IpAddr = address.parse().ok()?;
        if bits.is_empty()
            || bits.len() > 1 && bits.starts_with('0')
            || !bits.bytes().all(|b| b.is_ascii_digit())
        {
            return None;
        }
        let bits = bits.parse().ok()?;
        (bits <= Self::width(address)).then_some(Self { address, bits })
    }

    /// One address as a range of its own.
    pub fn host(address: IpAddr) -> Self {
        Self {
            address,
            bits: Self::width(address),
        }
    }

    fn width(address: IpAddr) -> u8 {
        if address.is_ipv4() { 32 } else { 128 }
    }

    pub fn masked(self) -> bool {
        prefix(self.address, self.bits) == top(self.address)
    }

    pub fn contains(self, address: IpAddr) -> bool {
        self.address.is_ipv4() == address.is_ipv4()
            && prefix(address, self.bits) == prefix(self.address, self.bits)
    }

    /// Whether the whole other range lies inside of this one.
    pub fn covers(self, other: Self) -> bool {
        self.bits <= other.bits && self.contains(other.address)
    }

    pub fn overlaps(self, other: Self) -> bool {
        self.covers(other) || other.covers(self)
    }

    /// In the order of the addresses: a range that overlaps any other one
    /// overlaps its neighbour.
    pub fn order(&self, other: &Self) -> Ordering {
        (self.address, self.bits).cmp(&(other.address, other.bits))
    }

    /// Google keeps the first two and the last two addresses of the primary
    /// range of a subnetwork.
    pub fn usable(self, address: Ipv4Addr) -> bool {
        let n = address.to_bits();
        [n.checked_sub(2), n.checked_add(2)]
            .into_iter()
            .all(|n| n.is_some_and(|n| self.contains(Ipv4Addr::from_bits(n).into())))
    }
}

#[test]
fn ranges_compare_within_their_family() {
    let range = |text| Range::parse(text).unwrap();
    assert!(range("10.0.0.0/16").overlaps(range("10.0.4.0/24")));
    assert!(!range("10.0.0.0/24").overlaps(range("10.0.1.0/24")));
    assert!(!range("0.0.0.0/0").overlaps(range("::/0")));
    assert!(range("::/0").covers(range("fd20::/20")));
    assert!(range("10.0.0.0/8").masked() && !range("10.0.0.1/8").masked());
    for bad in [
        "10.0.0.0",
        "10.0.0.0/33",
        "10.0.0.0/08",
        "010.0.0.0/8",
        "::/129",
        "a/8",
    ] {
        assert!(Range::parse(bad).is_none(), "{bad}");
    }
    assert_eq!(
        alloc::format!("{}", Range::host("10.1.2.3".parse().unwrap())),
        "10.1.2.3/32"
    );
}

#[test]
fn a_subnetwork_keeps_four_addresses() {
    let range = Range::parse("10.0.0.0/29").unwrap();
    let free: alloc::vec::Vec<u8> = (0..8)
        .filter(|n| range.usable(Ipv4Addr::new(10, 0, 0, *n)))
        .collect();
    assert_eq!(free, [2, 3, 4, 5]);
}
