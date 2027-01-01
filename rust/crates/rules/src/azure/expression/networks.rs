//! Networks in CIDR notation. Addresses count from the first of a network.
use super::*;
use crate::azure::network::Prefix;
use core::net::{IpAddr, Ipv4Addr, Ipv6Addr};

fn width(address: IpAddr) -> u32 {
    if address.is_ipv4() { 32 } else { 128 }
}

fn number(address: IpAddr) -> u128 {
    match address {
        IpAddr::V4(a) => a.to_bits().into(),
        IpAddr::V6(a) => a.to_bits(),
    }
}

/// The address with a number in the family of another one.
fn like(family: IpAddr, n: u128) -> Option<IpAddr> {
    Some(match family {
        IpAddr::V4(_) => Ipv4Addr::from_bits(u32::try_from(n).ok()?).into(),
        IpAddr::V6(_) => Ipv6Addr::from_bits(n).into(),
    })
}

/// The bits of a host part with this length.
fn hosts(bits: u32) -> u128 {
    u128::MAX.checked_shr(128 - bits).unwrap_or(0)
}

/// A network without host bits, and the number of bits for its hosts.
fn network(value: &Data) -> Result<(Prefix, u32), String> {
    let prefix =
        Prefix::parse(value.text_arg()?).ok_or("the value is not a network in CIDR notation.")?;
    let free = width(prefix.address) - u32::from(prefix.bits);
    let first = like(prefix.address, number(prefix.address) & !hosts(free));
    let address = first.unwrap_or(prefix.address);
    Ok((Prefix { address, ..prefix }, free))
}

pub(super) fn networks(name: &str, args: &[Data]) -> Result<Data, String> {
    let (prefix, free) = network(&args[0])?;
    let first = number(prefix.address);
    let show = |n: u128| {
        let address = like(prefix.address, n).map(|a| a.to_string());
        Text(address.unwrap_or_default().into())
    };
    match name {
        "parsecidr" => {
            let last = first | hosts(free);
            let mask = hosts(width(prefix.address)) & !hosts(free);
            let mut out = BTreeMap::from([
                ("network".into(), show(first)),
                ("netmask".into(), show(mask)),
                ("cidr".into(), Integer(prefix.bits.into())),
                ("firstUsable".into(), show(first)),
                ("lastUsable".into(), show(last)),
            ]);
            if prefix.is_ipv4() {
                out.insert("broadcast".into(), show(last));
                if free > 1 {
                    out.insert("firstUsable".into(), show(first + 1));
                    out.insert("lastUsable".into(), show(last - 1));
                }
            }
            Ok(Data::object(out))
        }
        "cidrsubnet" => {
            let (bits, index) = (args[1].integer_arg()?, args[2].integer_arg()?);
            let none = "the network has no subnet of that size with that index.";
            let own = u32::try_from(bits)
                .ok()
                .filter(|b| (prefix.bits.into()..=width(prefix.address)).contains(b))
                .ok_or(none)?;
            let index = u128::try_from(index)
                .ok()
                .filter(|n| *n <= hosts(own - u32::from(prefix.bits)))
                .ok_or(none)?;
            let at = index
                .checked_shl(width(prefix.address) - own)
                .unwrap_or_default();
            let address = like(prefix.address, first | at).ok_or(none)?;
            Ok(Text(
                Prefix {
                    address,
                    bits: own as u8,
                }
                .to_string()
                .into(),
            ))
        }
        _ => {
            let at = u128::try_from(args[1].integer_arg()?)
                .ok()
                .map(|n| n + 1)
                .filter(|n| *n <= hosts(free))
                .ok_or("the network has no host with that index.")?;
            Ok(show(first | at))
        }
    }
}

#[test]
fn networks_of_both_families() {
    let mut check = || Ok(());
    let mut b = Budget::new(1000, 1000, &mut check);
    for (src, want) in [
        ("parseCidr('10.1.2.3/20').lastUsable", Some("10.1.15.254")),
        ("parseCidr('10.1.2.3/20').netmask", Some("255.255.240.0")),
        ("parseCidr('10.0.0.1/32').firstUsable", Some("10.0.0.1")),
        (
            "parseCidr('2001:db8::1/0').lastUsable",
            Some("ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"),
        ),
        ("cidrSubnet('10.0.0.0/16',24,255)", Some("10.0.255.0/24")),
        ("cidrSubnet('fd00::/64',128,1)", Some("fd00::1/128")),
        ("cidrSubnet('10.0.0.0/16',24,256)", None),
        ("cidrSubnet('10.0.0.0/16',15,0)", None),
        ("cidrHost('10.0.0.0/30',2)", Some("10.0.0.3")),
        ("cidrHost('10.0.0.0/30',3)", None),
        ("cidrHost('10.0.0.0/30',-1)", None),
        ("parseCidr('10.0.0.0').network", None),
    ] {
        let node = super::super::parse(src, Dialect::Template).unwrap();
        let got = b.eval(&node, Dialect::Template).ok();
        assert_eq!(got, want.map(|text| Text(text.into())), "{src}");
    }
}
