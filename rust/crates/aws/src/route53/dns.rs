use super::{Error, Record, Result, invalid};
use std::{collections::BTreeSet, net::IpAddr};

pub(super) fn text(s: &str) -> bool {
    s.chars()
        .all(|c| c >= ' ' && !matches!(c, '\u{fffe}' | '\u{ffff}'))
}
pub(super) fn name(s: &str) -> Result<String> {
    if !s.is_ascii() {
        return Err(invalid("Only ASCII DNS names are supported."));
    }
    let plain = s.strip_suffix('.').unwrap_or(s);
    if !(1..=253).contains(&plain.len()) {
        return Err(invalid("Name must be a bounded ASCII DNS name."));
    }
    for label in plain.split('.') {
        if !(1..=63).contains(&label.len()) || label.starts_with('-') || label.ends_with('-') {
            return Err(invalid("Invalid DNS label."));
        }
        if !label
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'-')
        {
            return Err(invalid(
                "Only ASCII DNS labels are supported; wildcards and escaped names are unsupported.",
            ));
        }
    }
    Ok(plain.to_ascii_lowercase() + ".")
}
fn acm(s: &str) -> bool {
    s.as_bytes().get(33) == Some(&b'.')
        && s.starts_with('_')
        && s.as_bytes()[1..33].iter().all(u8::is_ascii_hexdigit)
}
fn acm_name(s: &str) -> Result<String> {
    let domain = name(&s[34..])?;
    if domain.len() + 34 > 254 {
        return Err(invalid("Name must be a bounded ASCII DNS name."));
    }
    Ok(s[..34].to_ascii_lowercase() + &domain)
}
pub(super) fn owner(s: &str, kind: &str) -> Result<String> {
    if !s.contains('_') || !matches!(kind, "" | "CNAME") {
        return name(s);
    }
    if acm(s) {
        return acm_name(s);
    }
    if !s.is_ascii() {
        return Err(invalid("Only ASCII DNS names are supported."));
    }
    let plain = s.strip_suffix('.').unwrap_or(s).to_ascii_lowercase();
    let (selector, domain) = plain
        .split_once("._domainkey.")
        .filter(|(key, domain)| plain.len() <= 253 && key.len() == 32 && domain.ends_with(".test"))
        .ok_or_else(|| invalid("Unsupported DNS record owner."))?;
    if !selector
        .bytes()
        .all(|b| b.is_ascii_lowercase() || matches!(b, b'2'..=b'7'))
    {
        return Err(invalid("Invalid local DKIM selector."));
    }
    name(domain)?;
    Ok(plain + ".")
}
fn inside(s: &str, zone: &str) -> bool {
    s == zone
        || s.strip_suffix(zone)
            .is_some_and(|label| label.ends_with('.'))
}
fn value(kind: &str, v: &str) -> Result<String> {
    if !(1..=1024).contains(&v.len()) || !text(v) {
        return Err(invalid("Invalid resource record value."));
    }
    match kind {
        "A" | "AAAA" => match v.parse::<IpAddr>() {
            Ok(IpAddr::V4(ip)) if kind == "A" => Ok(ip.to_string()),
            Ok(IpAddr::V6(ip)) if kind == "AAAA" && ip.to_ipv4_mapped().is_none() => {
                Ok(ip.to_string())
            }
            _ => Err(invalid("Address does not match record type.")),
        },
        "CNAME" if acm(v) => acm_name(v),
        "CNAME" | "PTR" => name(v),
        "MX" => {
            let mut fields = v.split_whitespace();
            let (Some(priority), Some(target), None) =
                (fields.next(), fields.next(), fields.next())
            else {
                return Err(invalid("MX requires preference and a domain."));
            };
            let n = priority
                .parse::<i64>()
                .ok()
                .filter(|n| (0..=65535).contains(n))
                .ok_or_else(|| invalid("Invalid MX preference."))?;
            Ok(format!("{n} {}", name(target)?))
        }
        "TXT" => {
            if v.len() > 257
                || !v
                    .strip_prefix('"')
                    .and_then(|s| s.strip_suffix('"'))
                    .is_some_and(|s| !s.contains(['"', '\\']))
            {
                return Err(invalid(
                    "TXT supports one quoted ASCII string up to 255 bytes without escapes.",
                ));
            }
            if !v.bytes().all(|b| (32..=126).contains(&b)) {
                return Err(invalid("TXT requires printable ASCII."));
            }
            Ok(v.into())
        }
        _ => Err(super::internal()),
    }
}
impl Record {
    pub(super) fn canonical(mut self, zone: &str) -> Result<Self> {
        self.name = owner(&self.name, &self.kind)?;
        if !inside(&self.name, zone) {
            return Err(invalid("Record name must be inside the selected zone."));
        }
        if !matches!(
            self.kind.as_str(),
            "A" | "AAAA" | "CNAME" | "TXT" | "MX" | "PTR"
        ) {
            return Err(invalid(
                "Only simple A, AAAA, CNAME, TXT, MX and PTR changes are supported.",
            ));
        }
        if !matches!(self.ttl, Some(0..=2147483647)) || !(1..=100).contains(&self.values.len()) {
            return Err(invalid("TTL and 1 to 100 resource records are required."));
        }
        if self.kind == "CNAME" && (self.name == zone || self.values.len() != 1) {
            return Err(invalid(
                "CNAME requires one target and cannot use the zone apex.",
            ));
        }
        for item in &mut self.values {
            *item = value(&self.kind, item)?;
        }
        self.values.sort();
        if self.values.windows(2).any(|v| v[0] == v[1]) {
            return Err(invalid("Duplicate resource records are unsupported."));
        }
        Ok(self)
    }
    pub(super) fn order(&self) -> (String, u8) {
        order(&self.name, &self.kind)
    }
}
pub(super) fn number(kind: &str) -> u8 {
    match kind {
        "A" => 1,
        "NS" => 2,
        "CNAME" => 5,
        "SOA" => 6,
        "PTR" => 12,
        "MX" => 15,
        "TXT" => 16,
        "AAAA" => 28,
        _ => 0,
    }
}
pub(super) fn order(name: &str, kind: &str) -> (String, u8) {
    let mut key = String::with_capacity(name.len());
    for label in name.strip_suffix('.').unwrap_or(name).rsplit('.') {
        key.push_str(label);
        key.push('.');
    }
    (key, number(kind))
}

pub(super) fn resolve<'a>(
    zone: &str,
    records: &'a [Record],
    name: &str,
    kind: &str,
) -> Result<(&'static str, &'a [String])> {
    if !inside(name, zone) {
        return Err(invalid("Name must be inside the hosted zone."));
    }
    let mut seen = BTreeSet::new();
    let mut current = name;
    for _ in 0..16 {
        if !seen.insert(current) {
            break;
        }
        let mut exists = false;
        let mut target = None;
        for r in records {
            if r.name == current {
                if r.kind == kind {
                    return Ok(("NOERROR", &r.values));
                }
                if r.kind == "CNAME" {
                    target = r.values.first();
                }
            }
            exists |= inside(&r.name, current);
        }
        let Some(next) = target else {
            return Ok((if exists { "NOERROR" } else { "NXDOMAIN" }, &[]));
        };
        if !inside(next, zone) {
            return Err(Error(
                "NotImplemented",
                "CNAME target is outside the selected zone; external resolution is unsupported."
                    .into(),
            ));
        }
        current = next;
    }
    Ok(("SERVFAIL", &[]))
}
