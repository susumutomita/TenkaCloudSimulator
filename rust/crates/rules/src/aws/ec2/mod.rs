//! Rules of Amazon EC2.
pub mod web;

use core::net::Ipv4Addr;

/// The address of the one instance of a stack in its subnet, counted from the
/// first. AWS keeps the addresses before it.
pub const INSTANCE: u32 = 4;
/// That of the network interface of a load balancer in each of its subnets.
pub const LOAD_BALANCER: u32 = 5;

/// An address of a subnet, if it has one with this number.
pub fn host(cidr: &str, number: u32) -> Option<Ipv4Addr> {
    let (address, bits) = cidr.split_once('/')?;
    let free = 32_u32.checked_sub(bits.parse().ok()?)?;
    let last = u32::MAX.checked_shr(32 - free).unwrap_or(0);
    let first = u32::from(address.parse::<Ipv4Addr>().ok()?) & !last;
    (number <= last).then(|| (first + number).into())
}

#[test]
fn a_host_is_counted_in_its_subnet() {
    let ip = |cidr, n| host(cidr, n).map(|a| a.octets());
    assert_eq!(ip("10.0.1.0/24", INSTANCE), Some([10, 0, 1, 4]));
    assert_eq!(ip("10.0.1.77/28", LOAD_BALANCER), Some([10, 0, 1, 69]));
    assert_eq!(ip("255.255.255.248/29", 7), Some([255; 4]));
    assert_eq!(ip("10.0.1.0/30", INSTANCE), None);
    assert_eq!(ip("0.0.0.0/0", 1), Some([0, 0, 0, 1]));
    assert_eq!(ip("10.0.1.0/33", 1), None);
}
