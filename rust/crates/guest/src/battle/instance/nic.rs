//! Deterministic, stack-scoped NIC metadata. A descriptor is not a grant to
//! attach a resource. The trusted issuer must still validate and bind it.
use super::LEASE;
use crate::{
    net::{
        arp,
        routes::{MAX_TCP_ROUTES, TcpRoute},
        sessions::ProbeNic,
    },
    probe::{
        attachment::Descriptor,
        owned::Config,
        scope::{Binding, Service},
    },
    seed::Ipv4Network,
};
use anyhow::{Context as _, Result, ensure};
use sha2::{Digest, Sha256};
use std::net::{IpAddr, Ipv4Addr};

fn allocation(cidr: &str) -> Result<(Ipv4Addr, u8)> {
    let (addr, width) = cidr.split_once('/').context(LEASE)?;
    let bits = width.parse::<u8>().ok().context(LEASE)?;
    // The original bounded stack reserves address offset four. At least
    // three host bits are required, including at the top of IPv4 space.
    ensure!(bits <= 29 && width == bits.to_string(), LEASE);
    let ip = addr.parse::<Ipv4Addr>().ok().context(LEASE)?;
    let base = u32::from(ip) & u32::MAX.checked_shl(32 - u32::from(bits)).unwrap_or(0);
    Ok(((base + 4).into(), bits))
}

pub fn descriptor<'a>(
    account: &str,
    deployment: &str,
    instance: &str,
    subnet_cidr: &str,
    gateway_ipv4: &str,
    ingress: impl IntoIterator<Item = (&'a str, i64, i64)>,
) -> Result<(Descriptor, Ipv4Network)> {
    let (guest, bits) = allocation(subnet_cidr)?;
    let gateway = gateway_ipv4.parse::<IpAddr>().ok().context(LEASE)?;
    let h = Sha256::new()
        .chain_update(deployment)
        .chain_update([0])
        .chain_update(instance)
        .finalize();
    let mac = [2, h[0], h[1], h[2], h[3], h[4]];
    let local = [2, h[5], h[6], h[7], h[8], h[9]];
    let mut ports = vec![80, 8080];
    for (protocol, from, to) in ingress {
        let port = from as u16;
        if protocol == "tcp" && from == to && !ports.contains(&port) {
            ports.push(port);
            if ports.len() == MAX_TCP_ROUTES {
                break;
            }
        }
    }
    let nic = ProbeNic {
        local_ip: [198, 51, 100, 2].into(),
        peer_ip: guest,
        local_mac: local,
        peer_mac: mac,
        service_ports: ports,
    };
    let mut incarnation = [0; 32];
    incarnation[0] = 1;
    let descriptor = Descriptor {
        config: Config {
            nic,
            paths: vec!["/".into(), "/healthz".into()],
            evidence_limit: 128,
        },
        binding: Binding {
            owner: Sha256::digest(account).into(),
            deployment: Sha256::digest(deployment).into(),
            lease: Sha256::digest(instance).into(),
            backend_incarnation: incarnation,
        },
        services: vec![
            Service {
                name: "frontend".into(),
                port: 80,
                path: "/".into(),
            },
            Service {
                name: "api".into(),
                port: 8080,
                path: "/healthz".into(),
            },
        ],
        passive: TcpRoute {
            local_ip: [169, 254, 169, 254].into(),
            peer_ip: guest,
            local_mac: local,
            peer_mac: mac,
            local_port: 80,
            peer_port: 0,
            any_peer_port: true,
        },
        arp: Some(arp::Config {
            guest_ip: guest.into(),
            gateway_ip: gateway,
            guest_mac: mac,
            gateway_mac: local,
        }),
    };
    let seed = Ipv4Network {
        mac_address: format!(
            "02:{:02x}:{:02x}:{:02x}:{:02x}:{:02x}",
            h[0], h[1], h[2], h[3], h[4]
        ),
        address: format!("{guest}/{bits}"),
        gateway: gateway.to_string(),
    };
    Ok((descriptor, seed))
}

#[cfg(test)]
mod tests;
