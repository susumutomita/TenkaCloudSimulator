//! Ports and timeouts of load balancer rules and NAT gateways.
use alloc::{string::String, vec::Vec};

/// A range of whole numbers with both ends.
pub type Range = (i64, i64);

pub const FRONTEND_PORTS: Range = (1, 65534);
pub const BACKEND_PORTS: Range = (1, 65535);
pub const RULE_MINUTES: Range = (4, 100);
pub const OUTBOUND_MINUTES: Range = (4, 120);
/// The minutes that an idle connection lives without a choice.
pub const MINUTES: i64 = 4;
/// The whole numbers of a probe.
pub const PROBE: [(&str, Range); 4] = [
    ("port", (1, 65535)),
    ("intervalInSeconds", (5, i32::MAX as i64)),
    ("numberOfProbes", (1, i32::MAX as i64)),
    ("probeThreshold", (1, 100)),
];
/// The most public addresses of a NAT gateway.
pub const ADDRESSES: usize = 16;

/// Whether a probe has a path exactly when its protocol asks for one.
pub fn probe_path(protocol: &str, path: &str) -> bool {
    if protocol == "Tcp" {
        path.is_empty()
    } else {
        path.starts_with('/')
    }
}

/// The frontend ports of a load balancing rule. Only a rule of an internal
/// load balancer for the protocol `All` has port 0 on both sides, which
/// stands for every port.
pub fn balanced(protocol: &str, frontend: i64, backend: i64, internal: bool) -> Option<Range> {
    let every = protocol == "All";
    if every != (frontend == 0) || every != (backend == 0) || every && !internal {
        return None;
    }
    Some((frontend, if every { 65535 } else { frontend }))
}

/// The frontend ports of an inbound NAT rule as they are written. A rule for a
/// backend pool has a range and the others have one port, so port 0 is none.
pub struct Inbound {
    pub port: Option<i64>,
    pub start: Option<i64>,
    pub end: Option<i64>,
    pub pool: bool,
}

impl Inbound {
    pub fn ports(&self) -> Option<Range> {
        let port = self.port.filter(|p| *p != 0);
        if port.is_some() == self.pool
            || self.start.is_some() != self.pool
            || self.end.is_some() != self.pool
        {
            return None;
        }
        match (port, self.start.zip(self.end)) {
            (Some(port), _) => Some((port, port)),
            (_, range) => range.filter(|(low, high)| low <= high),
        }
    }
}

/// Whether the outbound ports of each instance fit the number of frontends.
pub fn allocated(ports: i64, frontends: usize) -> bool {
    let most = i64::try_from(frontends).map_or(i64::MAX, |n| n.saturating_mul(64_000));
    (0..=most).contains(&ports) && ports % 8 == 0
}

/// The ports that a rule takes at a frontend.
pub struct Ports {
    pub frontend: String,
    pub protocol: String,
    pub range: Range,
}

/// The ports of the frontends that rules already have.
#[derive(Default)]
pub struct Taken(Vec<Ports>);

impl Taken {
    /// Take the ports for a rule, unless another one has any of them.
    pub fn take(&mut self, next: Ports) -> bool {
        let meets = |other: &Ports| {
            other.frontend == next.frontend
                && (other.protocol == next.protocol
                    || other.protocol == "All"
                    || next.protocol == "All")
                && other.range.0 <= next.range.1
                && next.range.0 <= other.range.1
        };
        if self.0.iter().any(meets) {
            return false;
        }
        self.0.push(next);
        true
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_rule_has_one_port_or_a_range() {
        assert_eq!(balanced("Tcp", 80, 8080, false), Some((80, 80)));
        assert_eq!(balanced("All", 0, 0, true), Some((0, 65535)));
        for (protocol, frontend, backend, internal) in [
            ("All", 0, 0, false),
            ("All", 80, 0, true),
            ("All", 0, 80, true),
            ("Tcp", 0, 80, true),
            ("Udp", 80, 0, true),
        ] {
            assert_eq!(balanced(protocol, frontend, backend, internal), None);
        }
        let ports = |port, start, end, pool| {
            Inbound {
                port,
                start,
                end,
                pool,
            }
            .ports()
        };
        assert_eq!(ports(Some(22), None, None, false), Some((22, 22)));
        assert_eq!(ports(Some(0), Some(50), Some(60), true), Some((50, 60)));
        assert_eq!(ports(None, Some(50), Some(50), true), Some((50, 50)));
        for (port, start, end, pool) in [
            (None, None, None, false),
            (Some(0), None, None, false),
            (Some(22), Some(50), Some(60), true),
            (Some(22), Some(50), None, false),
            (None, Some(50), Some(60), false),
            (None, None, None, true),
            (None, Some(60), Some(50), true),
        ] {
            assert_eq!(ports(port, start, end, pool), None);
        }
        assert!(allocated(0, 1) && allocated(64_000, 1) && allocated(128_000, 2));
        assert!(!allocated(-8, 1) && !allocated(12, 1) && !allocated(64_008, 1));
        assert!(probe_path("Tcp", "") && probe_path("Http", "/up"));
        assert!(!probe_path("Tcp", "/") && !probe_path("Https", "") && !probe_path("Http", "up"));
    }

    #[test]
    fn a_port_serves_one_rule_for_each_protocol() {
        let mut taken = Taken::default();
        let mut take = |frontend: &str, protocol: &str, range| {
            taken.take(Ports {
                frontend: frontend.into(),
                protocol: protocol.into(),
                range,
            })
        };
        assert!(take("a", "Tcp", (80, 80)));
        assert!(take("a", "Udp", (80, 80)));
        assert!(take("b", "Tcp", (80, 90)));
        assert!(!take("b", "Tcp", (90, 91)));
        assert!(!take("a", "All", (0, 65535)));
        assert!(take("c", "All", (0, 65535)));
        assert!(!take("c", "Tcp", (443, 443)));
    }
}
