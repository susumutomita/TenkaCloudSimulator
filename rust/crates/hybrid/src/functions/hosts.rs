//! Which hosts the functions of the emulator reach, and how. The decisions here take
//! values and return values; `client` opens the connections.
use crate::{Input, Reply, clock::Ctx};
use regex::Regex;
use std::{
    collections::{BTreeMap, BTreeSet},
    net::{IpAddr, Ipv4Addr, Ipv6Addr},
    sync::{Arc, LazyLock},
};

const MOST: usize = 32;
/// Stands for every public host that no other assignment names.
pub const ANY: &str = "*";

static NAME: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z](?:[a-z0-9-]{0,61}[a-z0-9])$")
        .expect("the pattern is valid")
});
static LOOPBACK: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^https://(127\.0\.0\.1:[1-9][0-9]{0,4})$").expect("the pattern is valid")
});

/// Why a host gave no answer. Its text can go to the function.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum NoAnswer {
    /// Nothing came back.
    Unreachable(String),
    /// The answer ended too early.
    Broken,
    /// It has more than 6 MiB.
    Large,
}

/// Sends a request for a host name, such as to the real host or to a local stand-in.
/// It follows no redirect. The URI of the request is absolute.
pub trait Way: Send + Sync {
    fn send(&self, ctx: &Ctx, request: Input) -> Result<Reply, NoAnswer>;
}

/// Where Tenka sends the requests for one host name.
#[derive(Clone)]
pub struct Host {
    /// The host and, if it is not 443, the port in the URI.
    pub address: String,
    pub way: Arc<dyn Way>,
}

pub type Hosts = BTreeMap<String, Host>;

/// What an operator assigns to a host name.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Target {
    Direct,
    /// Any public address, for `ANY`.
    Public,
    /// A host and a port of this computer.
    Local(String),
}

/// Reads `--aws-lambda-host`: name=direct, name=https://127.0.0.1:port and *=direct.
/// `local` tells that there is an authority for the addresses of this computer.
pub fn assignments(stated: &[String], local: bool) -> Result<BTreeMap<String, Target>, String> {
    let mut hosts = BTreeMap::new();
    for assignment in stated {
        let (name, target) = assignment.split_once('=').unwrap_or((assignment, ""));
        if name == ANY && target == "direct" {
            hosts.insert(ANY.into(), Target::Public);
            continue;
        }
        if !is_host_name(name) || hosts.contains_key(name) {
            return Err("expected distinct --aws-lambda-host <host name>=direct or <host name>=https://127.0.0.1:<port> assignments".into());
        }
        if aws_zone(name) {
            return Err(format!(
                "--aws-lambda-host cannot name {name}, because the emulators answer for AWS"
            ));
        }
        let target = match LOOPBACK.captures(target) {
            _ if target == "direct" => Target::Direct,
            None => {
                return Err(format!(
                    "--aws-lambda-host {name} must be direct or https://127.0.0.1:<port>"
                ));
            }
            Some(_) if !local => {
                return Err(format!(
                    "--aws-lambda-host {name} requires --aws-lambda-host-ca"
                ));
            }
            Some(found) => Target::Local(found[1].into()),
        };
        hosts.insert(name.into(), target);
    }
    Ok(hosts)
}

/// What is wrong before anything is read.
pub fn admissible(stated: &[String], authority: bool, functions: bool) -> Result<(), String> {
    match stated {
        [] if authority => Err("--aws-lambda-host-ca requires --aws-lambda-host".into()),
        [] => Ok(()),
        _ if !functions => Err(
            "--aws-lambda-host requires a policy that lets tenka provision AWS::Lambda::Function"
                .into(),
        ),
        _ if stated.len() > MOST => Err(format!("--aws-lambda-host accepts at most {MOST} hosts")),
        _ => Ok(()),
    }
}

pub fn is_host_name(name: &str) -> bool {
    name.len() <= 253 && NAME.is_match(name)
}

/// The domains of AWS itself. A sign-in or a function URL has another one than an API.
const AWS_ZONES: [&str; 8] = [
    ".amazonaws.com",
    ".amazonaws.com.cn",
    ".amazonaws.eu",
    ".api.aws",
    ".on.aws",
    ".aws.amazon.com",
    ".awsapps.com",
    ".awsapprunner.com",
];
/// More domains whose names an emulator answers.
const OWN_ZONES: [&str; 4] = [
    ".amazoncognito.com",
    ".cloudfront.net",
    ".localhost",
    ".invalid",
];

/// The domains whose names an emulator answers. A request for one of them must not
/// leave this computer.
pub fn own_zones() -> impl Iterator<Item = &'static str> {
    AWS_ZONES.into_iter().chain(OWN_ZONES)
}

/// A name in a zone. The domain itself belongs to it.
fn within(name: &str, mut zones: impl Iterator<Item = &'static str>) -> bool {
    zones.any(|zone| name.ends_with(zone) || name == &zone[1..])
}

pub fn own_zone(name: &str) -> bool {
    within(name, own_zones())
}

pub fn aws_zone(name: &str) -> bool {
    within(name, AWS_ZONES.into_iter())
}

/// The host for a name, and nothing for one that no function reaches.
pub fn find(hosts: &Hosts, name: &str) -> Option<Host> {
    hosts.get(name).cloned().or_else(|| {
        let any = hosts.get(ANY)?;
        (NAME.is_match(name) && !own_zone(name)).then(|| Host {
            address: name.into(),
            way: any.way.clone(),
        })
    })
}

/// The list that the layer of the functions reads: the names whose requests it hands
/// over, and the zones that `ANY` leaves out.
pub fn listed(hosts: &Hosts, more: impl IntoIterator<Item = String>) -> BTreeSet<String> {
    let mut names = hosts.keys().cloned().collect::<BTreeSet<_>>();
    if hosts.contains_key(ANY) {
        names.extend(own_zones().map(|zone| format!("!{zone}")));
    }
    names.extend(more);
    names
}

/// The networks that IANA lists as not globally reachable, and the ways to reach an
/// IPv4 address by an IPv6 one. A cloud or a VPN can answer in them, for example with
/// credentials of this computer.
const RESERVED_V4: [(Ipv4Addr, u32); 9] = [
    (Ipv4Addr::new(0, 0, 0, 0), 8),
    (Ipv4Addr::new(100, 64, 0, 0), 10),
    (Ipv4Addr::new(192, 0, 0, 0), 24),
    (Ipv4Addr::new(192, 0, 2, 0), 24),
    (Ipv4Addr::new(192, 88, 99, 0), 24),
    (Ipv4Addr::new(198, 18, 0, 0), 15),
    (Ipv4Addr::new(198, 51, 100, 0), 24),
    (Ipv4Addr::new(203, 0, 113, 0), 24),
    (Ipv4Addr::new(240, 0, 0, 0), 4),
];
const RESERVED_V6: [(Ipv6Addr, u32); 4] = [
    (Ipv6Addr::new(0x2001, 0, 0, 0, 0, 0, 0, 0), 23),
    (Ipv6Addr::new(0x2001, 0xdb8, 0, 0, 0, 0, 0, 0), 32),
    (Ipv6Addr::new(0x2002, 0, 0, 0, 0, 0, 0, 0), 16),
    (Ipv6Addr::new(0x3fff, 0, 0, 0, 0, 0, 0, 0), 20),
];
/// Where a provider without IPv4 offers the public IPv4 addresses.
const TRANSLATED: Ipv6Addr = Ipv6Addr::new(0x64, 0xff9b, 0, 0, 0, 0, 0, 0);

fn in_v4(ip: Ipv4Addr, (network, bits): (Ipv4Addr, u32)) -> bool {
    (ip.to_bits() ^ network.to_bits()) >> (32 - bits) == 0
}

fn in_v6(ip: Ipv6Addr, (network, bits): (Ipv6Addr, u32)) -> bool {
    (ip.to_bits() ^ network.to_bits()) >> (128 - bits) == 0
}

/// Whether an address is in the internet, and not on this computer or its networks. A
/// function in AWS does not reach those either.
pub fn is_public(ip: IpAddr) -> bool {
    let ip = match ip {
        IpAddr::V6(ip) => match ip.to_ipv4_mapped() {
            Some(ip) => ip,
            None if in_v6(ip, (TRANSLATED, 96)) => Ipv4Addr::from_bits(ip.to_bits() as u32),
            // Among IPv6 addresses, only 2000::/3 is public at all.
            None => {
                return ip.segments()[0] >> 13 == 1
                    && !RESERVED_V6.iter().any(|network| in_v6(ip, *network));
            }
        },
        IpAddr::V4(ip) => ip,
    };
    !(ip.is_loopback() || ip.is_link_local() || ip.is_private() || ip.is_multicast())
        && !RESERVED_V4.iter().any(|network| in_v4(ip, *network))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn stated(names: &[&str]) -> Vec<String> {
        names.iter().map(|name| (*name).into()).collect()
    }

    #[test]
    fn the_assignments_of_an_operator_are_checked() {
        for (hosts, local, message) in [
            (&["api.example.com=direct"][..], false, ""),
            (&["api.example.com=https://127.0.0.1:8443"], true, ""),
            (&["*=direct", "api.example.com=direct"], false, ""),
            (
                &["api.example.com=https://127.0.0.1:8443"],
                false,
                "requires --aws-lambda-host-ca",
            ),
            (
                &["a.example.com=direct", "a.example.com=direct"],
                false,
                "expected distinct",
            ),
            (&["*.example.com=direct"], false, "expected distinct"),
            (&["*=https://127.0.0.1:8443"], true, "expected distinct"),
            (&["192.0.2.1=direct"], false, "expected distinct"),
            (&["localhost=direct"], false, "expected distinct"),
            (&["API.example.com=direct"], false, "expected distinct"),
            (&["api.example.com:443=direct"], false, "expected distinct"),
            (&["api.example.com"], false, "must be direct or"),
            (
                &["api.example.com=https://192.0.2.1:443"],
                true,
                "must be direct or",
            ),
            (
                &["api.example.com=https://127.0.0.1:443/x"],
                true,
                "must be direct or",
            ),
            (
                &["sts.us-east-1.amazonaws.com=direct"],
                false,
                "the emulators answer for AWS",
            ),
            (
                &["lambda.us-east-1.api.aws=direct"],
                false,
                "the emulators answer for AWS",
            ),
        ] {
            match assignments(&stated(hosts), local) {
                Ok(_) => assert_eq!(message, "", "{hosts:?}"),
                Err(text) => assert!(
                    !message.is_empty() && text.contains(message),
                    "{hosts:?}: {text}"
                ),
            }
        }
        assert!(admissible(&[], true, true).is_err() && admissible(&[], false, false).is_ok());
        assert!(admissible(&stated(&["a.example=direct"]), false, false).is_err());
        assert!(admissible(&vec![String::new(); MOST + 1], false, true).is_err());
    }

    #[test]
    fn any_host_is_a_public_one() {
        struct Nowhere;
        impl Way for Nowhere {
            fn send(&self, _: &Ctx, _: Input) -> Result<Reply, NoAnswer> {
                Err(NoAnswer::Broken)
            }
        }
        let way: Arc<dyn Way> = Arc::new(Nowhere);
        let host = |address: &str| Host {
            address: address.into(),
            way: way.clone(),
        };
        let hosts = Hosts::from([(ANY.into(), host(ANY)), ("ship.example".into(), host("x"))]);
        for (name, found) in [
            ("ship.example", Some("x")),
            ("other.example", Some("other.example")),
            ("pool.auth.us-east-1.amazoncognito.com", None),
            ("d1.cloudfront.net", None),
            ("tide.invalid", None),
            ("192.0.2.1", None),
            ("localhost", None),
            ("amazonaws.com", None),
            ("console.aws.amazon.com", None),
        ] {
            let address = find(&hosts, name).map(|host| host.address);
            assert_eq!(address.as_deref(), found, "{name}");
        }
        assert!(listed(&hosts, []).contains("!.amazonaws.com"));
        for (address, public) in [
            ("8.8.4.4", true),
            ("2600::7", true),
            ("64:ff9b::808:404", true),
            ("100.100.100.200", false),
            ("192.0.0.192", false),
            ("198.18.0.1", false),
            ("240.0.0.1", false),
            ("255.255.255.255", false),
            ("224.0.0.1", false),
            ("0.1.2.3", false),
            ("64:ff9b::a9fe:a9fe", false),
            ("64:ff9b:1::7", false),
            ("2002:7f00:1::", false),
            ("2001:db8::7", false),
            ("fec0::1", false),
            ("::7f00:1", false),
            ("127.0.0.1", false),
            ("10.1.2.3", false),
            ("192.168.0.7", false),
            ("169.254.169.254", false),
            ("::1", false),
            ("::ffff:127.0.0.1", false),
            ("fe80::1", false),
        ] {
            assert_eq!(is_public(address.parse().unwrap()), public, "{address}");
        }
    }
}
