use super::*;

const ACCOUNT: &str = "000000000000";
const INSTANCE: &str = "i-0123456789abcdef0";

#[test]
fn instance_descriptor_and_seed_are_bound_to_same_owner() {
    let (d, seed) = descriptor(ACCOUNT, "stack", INSTANCE, "10.0.1.0/24", "10.0.1.1", []).unwrap();
    let nic = &d.config.nic;
    assert_eq!(nic.peer_ip.to_string(), "10.0.1.4");
    assert_eq!(nic.local_ip.to_string(), "198.51.100.2");
    assert_eq!(nic.peer_mac, [2, 0xf3, 0xd7, 0x12, 0x16, 0xb1]);
    assert_eq!(nic.local_mac, [2, 0xa0, 0xc4, 0xd6, 0x82, 0xc4]);
    assert_eq!(seed.mac_address, "02:f3:d7:12:16:b1");
    assert_eq!(seed.address, "10.0.1.4/24");
    assert_eq!(seed.gateway, "10.0.1.1");
    assert_eq!(nic.service_ports, [80, 8080]);
    assert_eq!(d.config.paths, ["/", "/healthz"]);
    assert_eq!(d.config.evidence_limit, 128);
    assert_eq!(d.services.len(), 2);
    for (i, (name, port, path)) in [("frontend", 80, "/"), ("api", 8080, "/healthz")]
        .into_iter()
        .enumerate()
    {
        let v = &d.services[i];
        assert_eq!(
            (v.name.as_str(), v.port, v.path.as_str()),
            (name, port, path)
        );
    }
    let arp = d.arp.unwrap();
    assert_eq!(arp.guest_ip, nic.peer_ip);
    assert_eq!(arp.gateway_ip.to_string(), seed.gateway);
    assert_eq!(arp.gateway_mac, nic.local_mac);
    assert_eq!(arp.guest_mac, nic.peer_mac);
    assert_eq!(d.passive.local_ip.to_string(), "169.254.169.254");
    assert_eq!(d.passive.local_port, 80);
    assert!(d.passive.any_peer_port);
    assert_eq!(d.passive.peer_ip, nic.peer_ip);
    assert_eq!(d.passive.local_mac, nic.local_mac);
    assert_eq!(d.passive.peer_mac, nic.peer_mac);
    let (again, _) =
        descriptor(ACCOUNT, "stack", INSTANCE, "10.0.1.250/24", "10.0.1.1", []).unwrap();
    assert_eq!(again.config.nic.peer_mac, nic.peer_mac);
    assert_eq!(again.config.nic.peer_ip, nic.peer_ip);
    let (other, _) =
        descriptor(ACCOUNT, "stack", "i-other", "10.0.1.0/24", "10.0.1.1", []).unwrap();
    assert_ne!(other.config.nic.peer_mac, nic.peer_mac);
    assert_ne!(other.binding.lease, d.binding.lease);
    assert_eq!(other.binding.owner, d.binding.owner);
    assert_eq!(other.binding.deployment, d.binding.deployment);
    assert_eq!(d.binding.backend_incarnation[0], 1);
    assert_eq!(d.binding.backend_incarnation[1..], [0; 31]);
}

#[test]
fn invalid_network_fails_before_allocation() {
    for cidr in [
        "bad",
        "fd00::/64",
        "10.0.1.0/30",
        "255.255.255.255/32",
        "10.0.1.0/024",
        "10.0.1.0/+24",
        "10.0.1.0/33",
    ] {
        assert!(
            descriptor(ACCOUNT, "stack", INSTANCE, cidr, "10.0.1.1", []).is_err(),
            "{cidr}"
        );
    }
    assert!(descriptor(ACCOUNT, "stack", INSTANCE, "10.0.1.0/24", "gateway", []).is_err());
}

#[test]
fn single_tcp_ingress_preserves_first_occurrence_up_to_route_bound() {
    let ingress = [
        ("tcp", 80, 80),
        ("udp", 1, 1),
        ("tcp", 2, 3),
        ("TCP", 4, 4),
        ("tcp", 443, 443),
        ("tcp", 443, 443),
        ("tcp", 22, 22),
        ("tcp", 23, 23),
        ("tcp", 24, 24),
        ("tcp", 25, 25),
        ("tcp", 26, 26),
        ("tcp", 27, 27),
    ];
    let (d, seed) = descriptor(
        ACCOUNT,
        "stack",
        INSTANCE,
        "255.255.255.255/29",
        "10.0.0.1",
        ingress,
    )
    .unwrap();
    assert_eq!(
        d.config.nic.service_ports,
        [80, 8080, 443, 22, 23, 24, 25, 26]
    );
    assert_eq!(seed.address, "255.255.255.252/29");
    assert_eq!(d.services.len(), 2);
}
