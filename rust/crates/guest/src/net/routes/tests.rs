use super::*;
use crate::net::packet::test_frame;

fn active() -> TcpRoute {
    TcpRoute {
        local_ip: Ipv4Addr::new(192, 0, 2, 10),
        peer_ip: Ipv4Addr::new(10, 0, 1, 4),
        local_mac: [2, 0, 0, 0, 0, 1],
        peer_mac: [2, 0, 0, 0, 0, 2],
        local_port: 40000,
        peer_port: 80,
        any_peer_port: false,
    }
}

#[test]
fn separate_services_and_keep_constructor_order() {
    let a = active();
    let b = TcpRoute {
        local_ip: Ipv4Addr::new(169, 254, 1, 1),
        local_port: 80,
        peer_port: 0,
        any_peer_port: true,
        ..a
    };
    let mut input = [a, b];
    let routes = TcpRoutes::new(&input).unwrap();
    input.reverse();
    for (index, r) in [a, b].into_iter().enumerate() {
        for port in [80, 8080, u16::MAX] {
            let local = (r.local_mac, r.local_ip, r.local_port);
            let peer = (r.peer_mac, r.peer_ip, port);
            let expected = if index == 1 || port == 80 {
                Ok(index)
            } else {
                Err(RouteError::NoMatch)
            };
            for (dir, from, to) in [
                (TcpDirection::FromPeer, peer, local),
                (TcpDirection::ToPeer, local, peer),
            ] {
                let frame = test_frame(from, to, &[]);
                assert_eq!(routes.classify(dir, &frame), expected);
                assert_eq!(
                    routes.classify(dir, &test_frame(to, from, &[])),
                    Err(RouteError::NoMatch)
                );
                assert!(matches!(
                    routes.classify(dir, &frame[..30]),
                    Err(RouteError::Packet(_))
                ));
            }
        }
    }
}

#[test]
fn reject_invalid_or_ambiguous_configuration() {
    let a = active();
    let any = TcpRoute {
        peer_port: 0,
        any_peer_port: true,
        ..a
    };
    for pair in [[a, a], [a, any], [any, a], [any, any]] {
        assert!(matches!(TcpRoutes::new(&pair), Err(RouteError::Config)));
    }
    let mut routes: Vec<_> = (1..=8)
        .map(|peer_port| TcpRoute { peer_port, ..a })
        .collect();
    assert!(TcpRoutes::new(&routes).is_ok());
    routes.push(TcpRoute { peer_port: 9, ..a });
    assert!(TcpRoutes::new(&routes).is_err());
    assert!(TcpRoutes::new(&[]).is_err());
    for route in [
        TcpRoute {
            local_ip: a.peer_ip,
            ..a
        },
        TcpRoute {
            peer_ip: Ipv4Addr::new(169, 254, 1, 1),
            ..a
        },
        TcpRoute {
            local_ip: Ipv4Addr::LOCALHOST,
            ..a
        },
        TcpRoute {
            peer_ip: Ipv4Addr::UNSPECIFIED,
            ..a
        },
        TcpRoute {
            local_ip: Ipv4Addr::BROADCAST,
            ..a
        },
        TcpRoute {
            peer_ip: Ipv4Addr::new(224, 0, 0, 2),
            ..a
        },
        TcpRoute {
            local_mac: [0; 6],
            ..a
        },
        TcpRoute {
            peer_mac: a.local_mac,
            ..a
        },
        TcpRoute {
            peer_mac: [1; 6],
            ..a
        },
        TcpRoute { local_port: 0, ..a },
        TcpRoute { peer_port: 0, ..a },
        TcpRoute {
            any_peer_port: true,
            ..a
        },
    ] {
        assert!(matches!(TcpRoutes::new(&[route]), Err(RouteError::Config)));
    }
}
