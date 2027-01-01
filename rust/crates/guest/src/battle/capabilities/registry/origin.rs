use std::net::Ipv6Addr;
fn port(s: &str) -> bool {
    s.is_empty()
        || s.strip_prefix(':')
            .is_some_and(|p| p.bytes().all(|b| b.is_ascii_digit()))
}
fn name(s: &str, zone: bool) -> bool {
    let mut it = s.bytes();
    while let Some(b) = it.next() {
        if b == b'%' {
            let hex = |v: u8| char::from(v).to_digit(16);
            let (Some(a), Some(b)) = (it.next().and_then(hex), it.next().and_then(hex)) else {
                return false;
            };
            let byte = (a * 16 + b) as u8;
            if byte != b'%'
                && if zone {
                    byte != b' ' && !allowed(byte)
                } else {
                    byte < 128
                }
            {
                return false;
            }
        } else if !allowed(b) {
            return false;
        }
    }
    true
}
fn allowed(b: u8) -> bool {
    b >= 128 || b.is_ascii_alphanumeric() || b"-_.~!$&'()*+,;=:[]<>\"".contains(&b)
}
pub(super) fn valid_host(host: &str) -> bool {
    if host.is_empty() {
        return false;
    }
    if let Some(rest) = host.strip_prefix('[') {
        let Some((ip, suffix)) = rest.rsplit_once(']') else {
            return false;
        };
        if !port(suffix) || ip.contains('[') {
            return false;
        }
        let addr = if let Some((addr, zone)) = ip.split_once("%25") {
            if zone.is_empty() || !name(zone, true) {
                return false;
            }
            addr
        } else {
            ip
        };
        addr.parse::<Ipv6Addr>().is_ok()
    } else {
        let end = host.find(':').unwrap_or(host.len());
        !host.contains('[') && port(&host[end..]) && name(&host[..end], false)
    }
}
#[test]
fn host_and_port() {
    for v in [
        "localhost:",
        "localhost:123456",
        "[::1]:443",
        "[fe80::1%25en0]",
        "例.example",
    ] {
        assert!(valid_host(v), "{v}")
    }
    for v in [
        "",
        "localhost:abc",
        "[abc]",
        "[127.0.0.1]",
        "[::1]:x",
        "bad%20host",
        "a:b:2",
    ] {
        assert!(!valid_host(v), "{v}")
    }
}
