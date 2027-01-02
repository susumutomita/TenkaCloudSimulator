//! Cloud DNS metadata decisions. The adapter owns project-scoped reads,
//! transactional writes, history receipts, and the persisted byte budget.
use alloc::collections::BTreeSet;
use alloc::format;
use alloc::string::String;
use alloc::vec;
use alloc::vec::Vec;
use core::net::{Ipv4Addr, Ipv6Addr};

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    Invalid(String),
    AlreadyExists,
    PreconditionFailed,
    QuotaExceeded,
    ContainerNotEmpty,
}

fn invalid(message: &str) -> Error {
    Error::Invalid(message.into())
}

/// An absolute lowercase domain.
pub fn domain(value: &str) -> bool {
    value.len() <= 253
        && value.strip_suffix('.').is_some_and(|name| {
            name.split('.').all(|label| {
                (1..=63).contains(&label.len())
                    && !label.starts_with('-')
                    && !label.ends_with('-')
                    && label.bytes().all(|b| {
                        b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'-' | b'_')
                    })
            })
        })
}

pub struct ZoneInput<'a> {
    pub name: &'a str,
    pub dns_name: &'a str,
    pub description: Option<&'a str>,
    pub visibility: &'a str,
    pub kind: &'a str,
}

impl ZoneInput<'_> {
    pub fn create(&self, exists: bool, zone_count: usize) -> Result<[Record; 2], Error> {
        if !self
            .name
            .as_bytes()
            .first()
            .is_some_and(u8::is_ascii_lowercase)
            || self.name.len() > 63
            || self.name.ends_with('-')
            || !self
                .name
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
            || !domain(self.dns_name)
            || self.description.is_none_or(|s| s.len() > 1024)
        {
            return Err(invalid(
                "Zone requires name, absolute lowercase dnsName and description of at most 1024 bytes.",
            ));
        }
        if !matches!(self.visibility, "" | "public") {
            return Err(invalid(
                "Only public metadata zones are supported; there is no DNS serving.",
            ));
        }
        if !matches!(self.kind, "" | "dns#managedZone") {
            return Err(invalid("Invalid zone kind."));
        }
        if exists {
            return Err(Error::AlreadyExists);
        }
        if zone_count >= 32 {
            return Err(Error::QuotaExceeded);
        }
        let apex = |rr_type: &str, value: &str| Record {
            kind: RECORD_KIND.into(),
            name: self.dns_name.into(),
            rr_type: rr_type.into(),
            ttl: Some(21600),
            data: vec![value.into()],
        };
        Ok([
            apex("NS", "ns1.tenkacloud.invalid."),
            apex(
                "SOA",
                "ns1.tenkacloud.invalid. hostmaster.tenkacloud.invalid. 1 21600 3600 259200 300",
            ),
        ])
    }
}

pub fn delete_zone(apex: &str, records: &[Record]) -> Result<(), Error> {
    if records
        .iter()
        .any(|r| r.name != apex || !matches!(r.rr_type.as_str(), "NS" | "SOA"))
    {
        return Err(Error::ContainerNotEmpty);
    }
    Ok(())
}

const RECORD_KIND: &str = "dns#resourceRecordSet";

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Record {
    pub kind: String,
    pub name: String,
    pub rr_type: String,
    pub ttl: Option<i64>,
    pub data: Vec<String>,
}

fn decimal(s: &str) -> bool {
    s.bytes().all(|c| c.is_ascii_digit())
        && (s == "0" || !s.starts_with('0'))
        && s.parse::<u16>().is_ok()
}

fn valid_data(rr_type: &str, value: &str) -> Result<bool, Error> {
    Ok(match rr_type {
        "A" => value.parse::<Ipv4Addr>().is_ok(),
        "AAAA" => value
            .parse::<Ipv6Addr>()
            .is_ok_and(|ip| ip.to_ipv4_mapped().is_none()),
        "CNAME" | "NS" | "PTR" => domain(value),
        "MX" => value
            .split_once(' ')
            .is_some_and(|(n, target)| decimal(n) && domain(target)),
        "SRV" => {
            let mut fields = value.split(' ');
            (0..3).all(|_| fields.next().is_some_and(decimal))
                && fields.next().is_some_and(|s| s == "." || domain(s))
                && fields.next().is_none()
        }
        "TXT" => {
            (2..=257).contains(&value.len())
                && value.starts_with('"')
                && value.ends_with('"')
                && value[1..value.len() - 1]
                    .bytes()
                    .all(|b| (32..=126).contains(&b) && !matches!(b, b'"' | b'\\'))
        }
        _ => return Err(invalid("Unsupported mutable RRset type.")),
    })
}

impl Record {
    fn key(&self) -> (&str, &str) {
        (&self.name, &self.rr_type)
    }

    fn normalize(&mut self) -> Result<(), Error> {
        if !domain(&self.name)
            || !matches!(self.ttl, Some(0..=2147483647))
            || !(1..=32).contains(&self.data.len())
        {
            return Err(invalid(
                "RRsets require an absolute lowercase name, ttl 0..2147483647 and 1..32 rrdatas.",
            ));
        }
        if !matches!(self.kind.as_str(), "" | RECORD_KIND) {
            return Err(invalid("Invalid RRset kind."));
        }
        if self.rr_type == "CNAME" && self.data.len() != 1 {
            return Err(invalid("A CNAME requires one target."));
        }
        let mut seen = BTreeSet::new();
        for value in &self.data {
            if value.is_empty() || value.len() > 1024 || !seen.insert(value) {
                return Err(invalid("Empty, duplicate or oversized rdata."));
            }
            if !valid_data(&self.rr_type, value)? {
                return Err(Error::Invalid(format!(
                    "Unsupported or malformed {} rdata.",
                    self.rr_type
                )));
            }
        }
        self.kind = RECORD_KIND.into();
        self.data.sort_unstable();
        Ok(())
    }
}

/// Keep normalized request order for the history document. Only a checked
/// change can be applied after the adapter loads the zone.
#[derive(Debug)]
pub struct Change {
    additions: Vec<Record>,
    deletions: Vec<Record>,
}

impl Change {
    pub fn new(
        kind: &str,
        mut additions: Vec<Record>,
        mut deletions: Vec<Record>,
    ) -> Result<Self, Error> {
        if !(1..=64).contains(&(additions.len() + deletions.len())) {
            return Err(invalid("Change requires 1..64 total additions/deletions."));
        }
        if !matches!(kind, "" | "dns#change") {
            return Err(invalid("Invalid change kind."));
        }
        for group in [&mut additions, &mut deletions] {
            let mut seen = BTreeSet::new();
            for record in group {
                record.normalize()?;
                if !seen.insert(record.key()) {
                    return Err(invalid(
                        "A change cannot repeat an RRset within additions or deletions.",
                    ));
                }
            }
        }
        Ok(Self {
            additions,
            deletions,
        })
    }

    pub fn additions(&self) -> &[Record] {
        &self.additions
    }

    pub fn deletions(&self) -> &[Record] {
        &self.deletions
    }

    /// Return the complete expected snapshot for post-write verification.
    /// Failure leaves the caller's original snapshot intact.
    pub fn apply(
        &self,
        apex: &str,
        current: &[Record],
        history_len: usize,
    ) -> Result<Vec<Record>, Error> {
        let suffix = format!(".{apex}");
        for r in self.additions.iter().chain(&self.deletions) {
            if r.name != apex && !r.name.ends_with(&suffix) {
                return Err(invalid("RRset name must belong to the managed zone."));
            }
            if r.name == apex && matches!(r.rr_type.as_str(), "NS" | "SOA" | "CNAME") {
                return Err(invalid(
                    "Synthetic apex NS/SOA are protected and apex CNAME is invalid.",
                ));
            }
        }
        let mut next = current.to_vec();
        for r in &self.deletions {
            let index = next
                .iter()
                .position(|old| old.key() == r.key() && old.ttl == r.ttl && old.data == r.data)
                .ok_or(Error::PreconditionFailed)?;
            next.remove(index);
        }
        for r in &self.additions {
            if next.iter().any(|old| old.key() == r.key()) {
                return Err(Error::AlreadyExists);
            }
            next.push(r.clone());
        }
        if next.len() > 256 {
            return Err(Error::QuotaExceeded);
        }
        for alias in next.iter().filter(|r| r.rr_type == "CNAME") {
            if next
                .iter()
                .any(|r| r.name == alias.name && r.rr_type != "CNAME")
            {
                return Err(invalid(
                    "A CNAME cannot coexist with another RRset at the same name.",
                ));
            }
        }
        // Deletion-only changes remain available for cleanup.
        if history_len >= 128 && !self.additions.is_empty() {
            return Err(Error::QuotaExceeded);
        }
        Ok(next)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    // Compare the pre-write snapshots with the lifecycle in Go's
    // TestDNSBudgetsKeepDeletionCleanupPossible.
    #[test]
    fn replacement_and_cleanup_at_history_limit() {
        let zone = ZoneInput {
            name: "orchard",
            dns_name: "orchard.test.",
            description: Some("local"),
            visibility: "",
            kind: "",
        };
        let initial = zone.create(false, 0).unwrap();
        let record = |value: &str| Record {
            kind: String::new(),
            name: "plum.orchard.test.".into(),
            rr_type: "A".into(),
            ttl: Some(60),
            data: vec![value.into()],
        };
        let first = record("192.0.2.1");
        let second = record("192.0.2.2");
        let add = Change::new("", vec![first.clone()], vec![]).unwrap();
        let saved = add.apply(zone.dns_name, &initial, 0).unwrap();
        let replace = Change::new("", vec![second.clone()], vec![first]).unwrap();
        let last = replace.apply(zone.dns_name, &saved, 127).unwrap();
        assert_eq!(last[2].data, second.data);
        assert_eq!(saved[2].data, add.additions()[0].data);
        assert_eq!(
            replace.apply(zone.dns_name, &last, 128),
            Err(Error::PreconditionFailed)
        );
        assert_eq!(
            replace.apply(zone.dns_name, &saved, 128),
            Err(Error::QuotaExceeded)
        );
        assert_eq!(
            delete_zone(zone.dns_name, &last),
            Err(Error::ContainerNotEmpty)
        );
        let cleanup = Change::new("", vec![], vec![second]).unwrap();
        let empty = cleanup.apply(zone.dns_name, &last, 128).unwrap();
        assert_eq!(empty, initial);
        assert_eq!(delete_zone(zone.dns_name, &empty), Ok(()));
    }
}
