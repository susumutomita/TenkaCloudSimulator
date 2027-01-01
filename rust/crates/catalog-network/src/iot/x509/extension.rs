//! The extensions of a certificate. A known one must have its official form.
use super::{
    OCTETS, SEQUENCE,
    der::{BOOLEAN, Der, INTEGER, OID},
    names::{address, domain, mailbox, uri},
};
use std::collections::BTreeSet;

const AUTHORITY_ACCESS: &[u8] = &[0x2b, 6, 1, 5, 5, 7, 1, 1];

pub(super) fn check(mut extensions: Der<'_>) -> Option<()> {
    let mut seen = BTreeSet::new();
    let mut found = Vec::new();
    while !extensions.is_empty() {
        let mut extension = extensions.read(SEQUENCE)?;
        let id = extension.oid()?;
        let critical = extension.starts(BOOLEAN) && extension.boolean()?;
        let value = extension.read(OCTETS)?;
        if !seen.insert(id) {
            return None;
        }
        found.push((id, critical, value));
    }
    found
        .into_iter()
        .all(|(id, critical, value)| known(id, critical, value).is_some())
        .then_some(())
}

fn known(id: &[u8], critical: bool, mut value: Der<'_>) -> Option<()> {
    if id == AUTHORITY_ACCESS {
        let mut list = value.read(SEQUENCE).filter(|_| !critical)?;
        while !list.is_empty() {
            let mut access = list.read(SEQUENCE)?;
            access.oid()?;
            access.optional(0x86)?;
        }
        return Some(());
    }
    let Some(&[number]) = id.strip_prefix(&[0x55, 0x1d]) else {
        return Some(());
    };
    match number {
        // Key usage.
        15 => value.bits().map(drop),
        // Subject key identifier.
        14 => value.read(OCTETS).filter(|_| !critical).map(drop),
        // Subject alternative names.
        17 => names(value.read(SEQUENCE)?),
        // Basic constraints.
        19 => {
            let mut constraints = value.read(SEQUENCE)?;
            if constraints.starts(BOOLEAN) {
                constraints.boolean()?;
            }
            if constraints.starts(INTEGER) {
                constraints.small().filter(|length| *length >= 0)?;
            }
            Some(())
        }
        // Name constraints.
        30 => {
            let mut both = value.read(SEQUENCE).filter(|_| value.is_empty())?;
            let trees = [both.optional(0xa0)?, both.optional(0xa1)?];
            let named = trees.iter().flatten().any(|tree| !tree.is_empty());
            (named && both.is_empty()).then_some(())?;
            trees.into_iter().flatten().try_for_each(limits)
        }
        // Distribution points of revocation lists.
        31 => {
            let mut points = value.read(SEQUENCE)?;
            while !points.is_empty() {
                let Some(mut name) = points.read(SEQUENCE)?.optional(0xa0)? else {
                    continue;
                };
                let mut full = name.read(0xa0)?;
                while full.starts(0x86) {
                    full.read(0x86)?;
                }
            }
            Some(())
        }
        // Certificate policies, each once.
        32 => {
            let mut seen = BTreeSet::new();
            let mut policies = value.read(SEQUENCE)?;
            while !policies.is_empty() {
                seen.insert(policies.read(SEQUENCE)?.long_oid()?)
                    .then_some(())?;
            }
            Some(())
        }
        // Policy mappings. The reference keeps them as they are.
        33 => {
            let mut mappings = value.read(SEQUENCE)?;
            while !mappings.is_empty() {
                let mut pair = mappings.read(SEQUENCE)?;
                pair.read(OID)?;
                pair.read(OID)?;
            }
            Some(())
        }
        // Authority key identifier.
        35 => {
            let mut identifier = value.read(SEQUENCE).filter(|_| !critical)?;
            identifier.optional(0x80).map(drop)
        }
        // Policy constraints.
        36 => {
            let mut constraints = value.read(SEQUENCE)?;
            for tag in [0x80, 0x81] {
                if constraints.starts(tag) {
                    constraints.small_as(tag)?;
                }
            }
            Some(())
        }
        // Inhibit any policy.
        54 => value.small().map(drop),
        // Extended key usage.
        37 => {
            let mut usages = value.read(SEQUENCE)?;
            while !usages.is_empty() {
                usages.oid()?;
            }
            Some(())
        }
        _ => Some(()),
    }
}

fn names(mut names: Der<'_>) -> Option<()> {
    while !names.is_empty() {
        let name = names.any()?;
        let sound = match name.tag {
            // Mail addresses and DNS names.
            0x81 | 0x82 => name.contents.is_ascii(),
            0x86 => ascii(name.contents).is_some_and(uri),
            0x87 => matches!(name.contents.len(), 4 | 16),
            _ => true,
        };
        sound.then_some(())?;
    }
    Some(())
}

fn ascii(text: &[u8]) -> Option<&str> {
    std::str::from_utf8(text)
        .ok()
        .filter(|text| text.is_ascii())
}

/// The names to which, or from which, a constraint limits a certificate.
fn limits(mut trees: Der<'_>) -> Option<()> {
    while !trees.is_empty() {
        let name = trees.read(SEQUENCE)?.any()?;
        let bytes = name.contents;
        let sound = match name.tag {
            0x81 if bytes.contains(&b'@') => bytes.is_ascii() && mailbox(bytes),
            0x81 | 0x82 => domain(bytes, true),
            0x86 => ascii(bytes).is_some_and(|text| !address(text)) && domain(bytes, true),
            0x87 => matches!(bytes.len(), 8 | 32) && is_mask(&bytes[bytes.len() / 2..]),
            _ => true,
        };
        sound.then_some(())?;
    }
    Some(())
}

/// Ones and then zeros.
fn is_mask(mask: &[u8]) -> bool {
    let ones = mask.iter().take_while(|b| **b == 0xff).count();
    let mut rest = mask[ones..].iter();
    rest.next()
        .is_none_or(|b| b.leading_ones() == 8 - b.trailing_zeros().min(8))
        && rest.all(|b| *b == 0)
}
