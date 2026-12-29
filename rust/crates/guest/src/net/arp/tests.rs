//! In-memory contract from guestnet/arp_test.go and arp_reply_match_test.go.
//! The two fixtures are independent of the responder's serialization.
use super::*;
use crate::net::frame::MAX_FRAME_BYTES;

fn config() -> Config {
    Config {
        guest_ip: "10.0.0.10".parse().unwrap(),
        gateway_ip: "10.0.0.1".parse().unwrap(),
        guest_mac: [2, 1, 2, 3, 4, 5],
        gateway_mac: [2, 6, 7, 8, 9, 10],
    }
}

const REQUEST: [u8; 42] = [
    255, 255, 255, 255, 255, 255, 2, 1, 2, 3, 4, 5, 8, 6, 0, 1, 8, 0, 6, 4, 0, 1, 2, 1, 2, 3, 4, 5,
    10, 0, 0, 10, 0, 0, 0, 0, 0, 0, 10, 0, 0, 1,
];

const REPLY: [u8; 60] = [
    2, 1, 2, 3, 4, 5, 2, 6, 7, 8, 9, 10, 8, 6, 0, 1, 8, 0, 6, 4, 0, 2, 2, 6, 7, 8, 9, 10, 10, 0, 0,
    1, 2, 1, 2, 3, 4, 5, 10, 0, 0, 10, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
];

#[test]
fn initial_lookup_and_directed_refresh_have_one_canonical_reply() {
    let c = config();
    let responder = Responder::new(c).unwrap();
    for destination in [[255; 6], c.gateway_mac] {
        for target in [[0; 6], c.gateway_mac] {
            for len in 42..=60 {
                let mut frame = REQUEST.to_vec();
                frame.resize(len, 0);
                frame[..6].copy_from_slice(&destination);
                frame[32..38].copy_from_slice(&target);
                let before = frame.clone();
                assert_eq!(responder.reply(&frame), Ok(REPLY));
                assert_eq!(frame, before);
            }
        }
    }
}

#[test]
fn configuration_checks_both_endpoints() {
    let c = config();
    let reject = |bad| assert!(matches!(Responder::new(bad), Err(Error::Config)));
    for text in [
        "0.0.0.0",
        "255.255.255.255",
        "224.0.0.1",
        "127.0.0.1",
        "169.254.1.1",
        "2001:db8::1",
        "::ffff:10.0.0.10",
    ] {
        let ip = text.parse().unwrap();
        reject(Config { guest_ip: ip, ..c });
        reject(Config {
            gateway_ip: ip,
            ..c
        });
    }
    for mac in [[0; 6], [255; 6], [1, 0, 0, 0, 0, 1]] {
        reject(Config {
            guest_mac: mac,
            ..c
        });
        reject(Config {
            gateway_mac: mac,
            ..c
        });
    }
    reject(Config {
        gateway_ip: c.guest_ip,
        ..c
    });
    reject(Config {
        gateway_mac: c.guest_mac,
        ..c
    });
    // Go's global unicast classification also permits private and reserved IPv4.
    for address in ["0.0.0.1", "192.168.0.1", "240.0.0.1"] {
        assert!(
            Responder::new(Config {
                guest_ip: address.parse().unwrap(),
                ..c
            })
            .is_ok()
        );
    }
}

#[test]
fn only_the_bound_guest_and_gateway_are_accepted() {
    let c = config();
    let responder = Responder::new(c).unwrap();
    let reject = |frame: &[u8]| assert_eq!(responder.reply(frame), Err(Error::Request));
    for len in 0..42 {
        reject(&REQUEST[..len]);
    }
    for len in [61, MAX_FRAME_BYTES, MAX_FRAME_BYTES + 1, 65536] {
        let mut frame = REQUEST.to_vec();
        frame.resize(len, 0);
        reject(&frame);
    }
    for index in 42..60 {
        let mut frame = [0; 60];
        frame[..42].copy_from_slice(&REQUEST);
        frame[index] = 1;
        reject(&frame);
    }
    for (offset, word) in [
        (12, 0x0800u16),
        (12, 0x8100),
        (12, 0x86dd),
        (14, 2),
        (16, 0x86dd),
        (20, 2),
        (20, 3),
        (20, 0x101),
    ] {
        let mut frame = REQUEST;
        frame[offset..offset + 2].copy_from_slice(&word.to_be_bytes());
        reject(&frame);
    }
    for mac in [
        [0; 6],
        c.guest_mac,
        [2, 0, 0, 0, 0, 99],
        [1, 0, 94, 0, 0, 1],
        [255; 6],
    ] {
        let mut frame = REQUEST;
        if mac != [255; 6] {
            frame[..6].copy_from_slice(&mac);
            reject(&frame);
        }
        if mac != [0; 6] {
            frame = REQUEST;
            frame[32..38].copy_from_slice(&mac);
            reject(&frame);
        }
    }
    for (offset, address) in [
        (28, [0; 4]),
        (28, [10, 0, 0, 1]),
        (38, [10, 0, 0, 10]),
        (38, [10, 0, 0, 2]),
    ] {
        let mut frame = REQUEST;
        frame[offset..offset + 4].copy_from_slice(&address);
        reject(&frame);
    }
    let mut frame = REQUEST;
    frame[11] ^= 1;
    frame[27] ^= 1;
    reject(&frame);
    for index in 0..42 {
        for bit in 0..8 {
            let mut frame = REQUEST;
            frame[index] ^= 1 << bit;
            reject(&frame);
        }
    }
    assert_eq!(responder.reply(&REQUEST), Ok(REPLY));
}

#[test]
fn reply_matching_checks_every_octet_including_padding() {
    let responder = Responder::new(config()).unwrap();
    assert!(responder.matches_reply(&REPLY));
    for index in 0..60 {
        let mut different = REPLY;
        different[index] ^= 1;
        assert!(!responder.matches_reply(&different));
    }
    let mut longer = REPLY.to_vec();
    longer.push(0);
    for other in [&[][..], &REPLY[..42], &REQUEST, &longer] {
        assert!(!responder.matches_reply(other));
    }
}

#[test]
#[expect(
    clippy::disallowed_methods,
    reason = "test concurrent access to a fixed in-memory binding"
)]
fn callers_receive_independent_bytes() {
    let responder = Responder::new(config()).unwrap();
    let mut input = REQUEST;
    let retained = responder.reply(&input).unwrap();
    input.fill(0);
    std::thread::scope(|scope| {
        for _ in 0..16 {
            scope.spawn(|| {
                for _ in 0..16 {
                    let mut reply = responder.reply(&REQUEST).unwrap();
                    assert_eq!(reply, REPLY);
                    reply.fill(0);
                }
            });
        }
    });
    assert_eq!(retained, REPLY);
    assert_eq!(responder.reply(&REQUEST), Ok(REPLY));
}

#[test]
fn each_binding_uses_its_own_identity() {
    let mut other = config();
    other.guest_mac[5] = 42;
    other.gateway_mac[5] = 43;
    other.guest_ip = "10.0.0.20".parse().unwrap();
    other.gateway_ip = "10.0.0.2".parse().unwrap();
    let responder = Responder::new(other).unwrap();
    let mut request = REQUEST;
    request[11] = 42;
    request[27] = 42;
    request[31] = 20;
    request[41] = 2;
    let mut expected = REPLY;
    expected[5] = 42;
    expected[11] = 43;
    expected[27] = 43;
    expected[31] = 2;
    expected[37] = 42;
    expected[41] = 20;
    assert_eq!(responder.reply(&REQUEST), Err(Error::Request));
    assert_eq!(responder.reply(&request), Ok(expected));
    assert!(!responder.matches_reply(&REPLY));
}
