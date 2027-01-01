//! Whether a reported value satisfies the criteria of a behavior. Criteria
//! describe what is normal, so a value that does not satisfy them breaches
//! the behavior.
use std::net::IpAddr;
use tenka_sim_aws_catalog::{attach::text, dispatch::Fields, operator::quote, raw::Raw};

#[derive(Debug, PartialEq)]
pub(super) enum Verdict {
    Normal,
    Breaching,
    /// The simulator cannot tell, for this reason.
    Unknown(String),
}

/// The members that a comparison reads, and whether it needs the value inside
/// the listed set.
const MEMBERSHIPS: &[(&str, &[&str], bool)] = &[
    ("in-cidr-set", &["cidrs"], true),
    ("not-in-cidr-set", &["cidrs"], false),
    ("in-port-set", &["ports"], true),
    ("not-in-port-set", &["ports"], false),
    ("in-set", &["strings", "numbers"], true),
    ("not-in-set", &["strings", "numbers"], false),
];

fn comparison(operator: &str) -> Option<fn(&f64, &f64) -> bool> {
    Some(match operator {
        "less-than" => f64::lt,
        "less-than-equals" => f64::le,
        "greater-than" => f64::gt,
        "greater-than-equals" => f64::ge,
        _ => return None,
    })
}

fn sent(fields: &Fields, member: &str) -> bool {
    !matches!(fields.get(member), None | Some(Raw::Null))
}

fn object<'a>(fields: &'a Fields, member: &str) -> Option<&'a Fields> {
    match fields.get(member) {
        Some(Raw::Object(nested)) => Some(nested),
        _ => None,
    }
}

pub(super) fn items<'a>(fields: &'a Fields, member: &str) -> &'a [Raw] {
    match fields.get(member) {
        Some(Raw::Array(items)) => items,
        _ => &[],
    }
}

fn float(value: &Raw) -> Option<f64> {
    match value {
        Raw::Number(number) => number.parse().ok().filter(|n: &f64| n.is_finite()),
        _ => None,
    }
}

/// The count or the number of a value.
fn number(fields: &Fields) -> Option<f64> {
    ["count", "number"]
        .iter()
        .find_map(|member| match fields.get(*member) {
            Some(number @ Raw::Number(_)) => Some(float(number)),
            _ => None,
        })
        .flatten()
}

pub(super) fn judge(behavior: &Fields, value: &Fields) -> Verdict {
    let unknown = |reason: &str| Verdict::Unknown(reason.into());
    let verdict = |normal| {
        if normal {
            Verdict::Normal
        } else {
            Verdict::Breaching
        }
    };
    let nothing = Fields::new();
    let criteria = object(behavior, "criteria").unwrap_or(&nothing);
    let expected = object(criteria, "value").unwrap_or(&nothing);
    let operator = text(criteria, "comparisonOperator");
    if sent(behavior, "metricDimension") {
        return unknown("metric dimensions are not evaluated");
    }
    if sent(criteria, "statisticalThreshold") {
        return unknown("statistical thresholds are not evaluated");
    }
    if sent(criteria, "mlDetectionConfig") {
        return unknown("machine learning is not evaluated");
    }
    if let Some(compare) = comparison(operator) {
        return match (number(value), number(expected)) {
            (Some(value), Some(limit)) => verdict(compare(&value, &limit)),
            _ => Verdict::Unknown(format!(
                "{operator} needs a count or number in the criteria and in the report"
            )),
        };
    }
    let Some((_, members, within)) = MEMBERSHIPS.iter().find(|(name, ..)| *name == operator) else {
        return unknown("the behavior has no criteria to compare with");
    };
    let Some(member) = members
        .iter()
        .find(|member| sent(expected, member) && sent(value, member))
    else {
        return Verdict::Unknown(format!(
            "{operator} needs {} in the criteria and in the report",
            members.join(" or ")
        ));
    };
    let listed = items(expected, member);
    for item in items(value, member) {
        let found = if *member == "cidrs" {
            among(item, listed, *within)
        } else {
            Ok(listed.iter().any(|other| same(item, other)))
        };
        match found {
            Err(reason) => return Verdict::Unknown(reason),
            Ok(found) if found != *within => return Verdict::Breaching,
            Ok(_) => {}
        }
    }
    Verdict::Normal
}

/// Two texts are compared as they are, and two numbers by their value.
fn same(a: &Raw, b: &Raw) -> bool {
    match (float(a), float(b)) {
        (None, None) => a == b,
        (a, b) => a == b,
    }
}

/// Look for an address range in a set. It counts as inside when one listed
/// range contains all of it, and as not outside when it overlaps one.
fn among(item: &Raw, listed: &[Raw], within: bool) -> Result<bool, String> {
    let reported = Range::read(item)?;
    let mut found = false;
    for other in listed {
        let other = Range::read(other)?;
        found |= other.overlaps(&reported) && (!within || other.bits <= reported.bits);
    }
    Ok(found)
}

pub(super) struct Range {
    /// The address from the highest bit on.
    address: u128,
    wide: bool,
    bits: u32,
}

impl Range {
    /// Read a CIDR block or a single IP address.
    pub(super) fn read(value: &Raw) -> Result<Self, String> {
        let text = match value {
            Raw::String(text) => text.as_str(),
            _ => "",
        };
        Self::parse(text)
            .ok_or_else(|| format!("{} is not a CIDR block or IP address", quote(text)))
    }

    fn parse(text: &str) -> Option<Self> {
        let (address, bits) = match text.rsplit_once('/') {
            Some((address, bits)) => (address, Some(bits)),
            None => (text, None),
        };
        let (address, wide, most) = match address.parse().ok()? {
            IpAddr::V4(v4) => (u128::from(v4.to_bits()) << 96, false, 32),
            IpAddr::V6(v6) => (v6.to_bits(), true, 128),
        };
        let bits = match bits {
            None => most,
            Some(bits) if bits.len() > 1 && bits.starts_with('0') => return None,
            Some(bits) if !bits.bytes().all(|b| b.is_ascii_digit()) => return None,
            Some(bits) => bits.parse().ok().filter(|bits| *bits <= most)?,
        };
        Some(Self {
            address,
            wide,
            bits,
        })
    }

    fn overlaps(&self, other: &Self) -> bool {
        let shared = self.bits.min(other.bits);
        let differing = (self.address ^ other.address).leading_zeros();
        self.wide == other.wide && differing >= shared
    }
}
