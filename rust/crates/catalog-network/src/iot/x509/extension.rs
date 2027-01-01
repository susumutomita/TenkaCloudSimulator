//! The extensions of a certificate. A known one must have its official form.
use super::{
    OCTETS, SEQUENCE,
    der::{BOOLEAN, Der, INTEGER},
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
        15 => value.flags(),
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
        // Certificate policies, each once.
        32 => {
            let mut seen = BTreeSet::new();
            let mut policies = value.read(SEQUENCE)?;
            while !policies.is_empty() {
                seen.insert(policies.read(SEQUENCE)?.oid()?).then_some(())?;
            }
            Some(())
        }
        // Authority key identifier.
        35 => {
            let mut identifier = value.read(SEQUENCE).filter(|_| !critical)?;
            identifier.optional(0x80).map(drop)
        }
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
            // Mail addresses, DNS names and URIs.
            0x81 | 0x82 | 0x86 => name.contents.is_ascii(),
            0x87 => match name.contents.len() {
                4 => true,
                16 => !name
                    .contents
                    .starts_with(&[0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff]),
                _ => false,
            },
            _ => true,
        };
        sound.then_some(())?;
    }
    Some(())
}
