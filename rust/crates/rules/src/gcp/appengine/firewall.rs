//! Which addresses may reach an application: the rules in the order of their
//! priority, of which the first that matches decides.
use alloc::{string::String, vec::Vec};
use core::net::IpAddr;

/// The priority of the rule that every application has for the rest.
pub const DEFAULT: i64 = i32::MAX as i64;
/// How many rules an application has besides the default one.
pub const MOST: usize = 100;
/// The address from which Cloud Tasks and Cloud Scheduler send.
/// https://docs.cloud.google.com/appengine/docs/standard/understanding-firewalls
pub const INTERNAL: IpAddr = IpAddr::V4(core::net::Ipv4Addr::new(0, 1, 0, 2));

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Rule {
    pub priority: i64,
    pub action: String,
    pub source_range: String,
    pub description: String,
}

/// An address and its IPv6 zone. A zone is never that of a client.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Address<'a> {
    ip: IpAddr,
    zone: &'a str,
}

impl From<IpAddr> for Address<'_> {
    fn from(ip: IpAddr) -> Self {
        Self {
            ip: ip.to_canonical(),
            zone: "",
        }
    }
}

impl<'a> Address<'a> {
    pub fn parse(text: &'a str) -> Option<Self> {
        let Some((ip, zone)) = text.split_once('%') else {
            return Some(text.parse::<IpAddr>().ok()?.into());
        };
        let ip = IpAddr::V6(ip.parse().ok()?);
        (!zone.is_empty()).then_some(Self { ip, zone })
    }
}

/// The address and the length of a CIDR range.
fn network(text: &str) -> Option<(IpAddr, u8)> {
    let (ip, bits) = text.rsplit_once('/')?;
    let ip: IpAddr = ip.parse().ok()?;
    if bits.len() > 1 && !matches!(bits.as_bytes()[0], b'1'..=b'9') {
        return None;
    }
    let bits = bits
        .bytes()
        .all(|b| b.is_ascii_digit())
        .then(|| bits.parse().ok())??;
    (bits <= if ip.is_ipv4() { 32 } else { 128 }).then_some((ip, bits))
}

pub fn is_range(text: &str) -> bool {
    text == "*" || Address::parse(text).is_some() || network(text).is_some()
}

impl Rule {
    pub fn matches(&self, client: Address<'_>) -> bool {
        if self.source_range == "*" {
            return true;
        }
        if let Some(one) = Address::parse(&self.source_range) {
            return one == client;
        }
        if !client.zone.is_empty() {
            return false;
        }
        match (network(&self.source_range), client.ip) {
            (Some((IpAddr::V4(net), bits)), IpAddr::V4(ip)) => {
                (net.to_bits() ^ ip.to_bits())
                    .checked_shr(32 - u32::from(bits))
                    .unwrap_or(0)
                    == 0
            }
            (Some((IpAddr::V6(net), bits)), IpAddr::V6(ip)) => {
                (net.to_bits() ^ ip.to_bits())
                    .checked_shr(128 - u32::from(bits))
                    .unwrap_or(0)
                    == 0
            }
            _ => false,
        }
    }

    /// Whether the members fit together, after the priority was checked.
    pub fn check(self) -> Result<Self, &'static str> {
        if !matches!(self.action.as_str(), "ALLOW" | "DENY") {
            return Err("action must be ALLOW or DENY.");
        }
        if !is_range(&self.source_range) {
            return Err("sourceRange must be *, an IP address or a CIDR range.");
        }
        if self.priority == DEFAULT && self.source_range != "*" {
            return Err("The default rule must match every address (sourceRange *).");
        }
        if self.description.chars().nth(400).is_some() {
            return Err("description is limited to 400 characters.");
        }
        Ok(self)
    }
}

/// Only a batch may name the default rule.
pub fn check_priority(priority: i64, batch: bool) -> Result<(), &'static str> {
    if (1..DEFAULT).contains(&priority) || batch && priority == DEFAULT {
        return Ok(());
    }
    Err("priority must be from 1 through 2147483646; 2147483647 is the default rule.")
}

pub fn allows(rules: &[Rule], client: IpAddr) -> bool {
    let client = client.into();
    rules
        .iter()
        .find(|r| r.matches(client))
        .is_some_and(|r| r.action == "ALLOW")
}

/// The default rule does not hold back a request of the project itself. Any
/// other rule can deny it.
pub fn allows_project(rules: &[Rule]) -> bool {
    let client = INTERNAL.into();
    rules
        .iter()
        .find(|r| r.priority != DEFAULT && r.matches(client))
        .is_none_or(|r| r.action == "ALLOW")
}

/// The rules of a batch without the default one, and the action of that.
/// Google adds a rule that allows all to a batch that has no default rule.
pub fn batch(given: Vec<Rule>) -> Result<(Vec<Rule>, &'static str), String> {
    let mut rules: Vec<Rule> = Vec::new();
    let mut default = None;
    for rule in given {
        if rules.iter().any(|r| r.priority == rule.priority)
            || rule.priority == DEFAULT && default.is_some()
        {
            return Err(alloc::format!(
                "Each ingress rule needs a distinct priority; {} repeats.",
                rule.priority
            ));
        }
        if rule.priority == DEFAULT {
            default = Some(if rule.action == "DENY" {
                "DENY"
            } else {
                "ALLOW"
            });
        } else {
            rules.push(rule);
        }
    }
    if rules.len() > MOST {
        return Err(TOO_MANY.into());
    }
    Ok((rules, default.unwrap_or("ALLOW")))
}

pub const TOO_MANY: &str =
    "The local App Engine simulator keeps at most 100 firewall rules besides the default rule.";

#[cfg(test)]
mod tests {
    use super::*;

    fn rule(priority: i64, action: &str, range: &str) -> Rule {
        Rule {
            priority,
            action: action.into(),
            source_range: range.into(),
            description: String::new(),
        }
    }

    #[test]
    fn the_first_rule_that_matches_decides() {
        let rules = [
            rule(1, "DENY", "10.0.0.5"),
            rule(2, "ALLOW", "10.0.0.0/8"),
            rule(3, "DENY", "2001:db8::/32"),
            rule(DEFAULT, "DENY", "*"),
        ];
        for (client, allowed) in [
            ("10.0.0.5", false),
            ("::ffff:10.0.0.6", true),
            ("11.0.0.1", false),
            ("2001:db8::1", false),
        ] {
            assert_eq!(allows(&rules, client.parse().unwrap()), allowed, "{client}");
        }
        assert!(allows_project(&rules));
        assert!(!allows_project(&[rule(9, "DENY", "0.1.0.0/16")]));
        assert!(!allows(&[], INTERNAL));
    }

    #[test]
    fn ranges_are_read_strictly() {
        for good in [
            "*",
            "::1",
            "fe80::1%eth0",
            "0.0.0.0/0",
            "::/0",
            "10.1.2.3/8",
            "::1/128",
        ] {
            assert!(is_range(good), "{good}");
        }
        for bad in [
            "",
            "10.0.0",
            "01.2.3.4",
            "1.2.3.4/33",
            "1.2.3.4/08",
            "1.2.3.4/+8",
            "1.2.3.4/",
            "fe80::1%",
            "1.2.3.4%a",
            "::/129",
        ] {
            assert!(!is_range(bad), "{bad}");
        }
        let all = rule(1, "ALLOW", "0.0.0.0/0");
        assert!(all.matches(Address::parse("255.1.1.1").unwrap()));
        assert!(!all.matches(Address::parse("::1").unwrap()));
        assert!(!rule(1, "ALLOW", "fe80::/10").matches(Address::parse("fe80::1%a").unwrap()));
    }
}
