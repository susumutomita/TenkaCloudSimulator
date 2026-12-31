//! Bounded NoCloud initialization media for a single guest incarnation.
//! The trusted lifecycle owner supplies a fresh ID and mounts the result
//! read-only. This module only copies data and never executes it.
mod iso;
#[cfg(test)]
mod tests;

use std::{fmt, net::Ipv4Addr};

pub const MAX_USER_DATA_BYTES: usize = 16 << 10;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Error {
    Network,
    Identity,
    UserData,
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            Self::Network => "invalid or unsupported private guest network configuration",
            Self::Identity => "invalid guest seed identity or hostname",
            Self::UserData => "guest seed user data must contain 1 to 16384 bytes",
        })
    }
}
impl std::error::Error for Error {}

/// Fixed NIC attributes selected by the host. This configuration grants no
/// connectivity and does not implement packet filtering or guest isolation.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Ipv4Network {
    pub mac_address: String,
    pub address: String,
    pub gateway: String,
}

impl Ipv4Network {
    fn valid(&self) -> bool {
        let mac = self.mac_address.as_bytes();
        // Require six lowercase hex octets, locally administered and unicast.
        if mac.len() != 17
            || !matches!(mac[1], b'2' | b'6' | b'a' | b'e')
            || !mac.iter().enumerate().all(|(i, &b)| {
                if i % 3 == 2 {
                    b == b':'
                } else {
                    b.is_ascii_hexdigit() && !b.is_ascii_uppercase()
                }
            })
            || !(10..=18).contains(&self.address.len())
            || !(7..=15).contains(&self.gateway.len())
        {
            return false;
        }
        let Some((ip, prefix)) = self.address.split_once('/') else {
            return false;
        };
        let (Ok(addr), Ok(bits), Ok(gateway)) = (
            ip.parse::<Ipv4Addr>(),
            prefix.parse::<u8>(),
            self.gateway.parse::<Ipv4Addr>(),
        ) else {
            return false;
        };
        if !(16..=28).contains(&bits)
            || !addr.is_private()
            || addr == gateway
            || self.address != format!("{addr}/{bits}")
            || gateway.to_string() != self.gateway
        {
            return false;
        }
        let mask = u32::MAX << (32 - bits);
        let network = addr.to_bits() & mask;
        let broadcast = network | !mask;
        [addr, gateway]
            .into_iter()
            .all(|ip| network < ip.to_bits() && ip.to_bits() < broadcast)
    }
    fn marshal(&self) -> Result<String, Error> {
        if !self.valid() {
            return Err(Error::Network);
        }
        // NoCloud network-config v1. Only validated, canonical literals can
        // appear in the fixed physical interface and static subnet mapping.
        Ok(format!(
            "version: 1
config:
  - type: physical
    name: eth0
    mac_address: \"{}\"
    mtu: 1500
    subnets:
      - type: static
        control: auto
        address: \"{}\"
        gateway: \"{}\"
",
            self.mac_address, self.address, self.gateway
        ))
    }
}

/// Create a cidata ISO with generated metadata and opaque user data.
pub fn build(instance_id: &str, host_name: &str, user_data: &[u8]) -> Result<Vec<u8>, Error> {
    prepare(instance_id, host_name, user_data, &[])
}

/// Include the separate network-config file. Validate it before other input,
/// matching BuildWithNetwork's error precedence.
pub fn build_with_network(
    instance_id: &str,
    host_name: &str,
    user_data: &[u8],
    config: &Ipv4Network,
) -> Result<Vec<u8>, Error> {
    prepare(
        instance_id,
        host_name,
        user_data,
        config.marshal()?.as_bytes(),
    )
}

fn prepare(id: &str, host: &str, data: &[u8], network: &[u8]) -> Result<Vec<u8>, Error> {
    if !(1..=128).contains(&id.len())
        || !id.as_bytes()[0].is_ascii_alphanumeric()
        || !id
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_'))
        || !(1..=63).contains(&host.len())
        || host.starts_with('-')
        || host.ends_with('-')
        || !host
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
    {
        return Err(Error::Identity);
    }
    if !(1..=MAX_USER_DATA_BYTES).contains(&data.len()) {
        return Err(Error::UserData);
    }
    // Keep names such as true and null as YAML strings.
    let metadata = format!("instance-id: \"{id}\"\nlocal-hostname: \"{host}\"\n");
    Ok(iso::image(metadata.as_bytes(), data, network))
}
