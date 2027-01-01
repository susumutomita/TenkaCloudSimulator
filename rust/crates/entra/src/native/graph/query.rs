//! The bounded query options of Graph: $select and an equality $filter.
use super::{
    answer::Fields,
    wire::{Query, parameters},
};
use regex::Regex;
use std::{collections::BTreeSet, sync::LazyLock};

pub(super) const SELECT: &str = "$select";
pub(super) const FILTER: &str = "$filter";

pub(super) type Selection = BTreeSet<String>;

/// The text in `displayName eq '…'`, where two quotes stand for one.
pub(super) fn name_filter(filter: &[u8]) -> Option<Vec<u8>> {
    let quoted = filter
        .strip_prefix(b"displayName eq '")?
        .strip_suffix(b"'")?;
    let mut name = Vec::with_capacity(quoted.len());
    let mut rest = quoted.iter();
    while let Some(&byte) = rest.next() {
        if byte == b'\'' && rest.next() != Some(&b'\'') {
            return None;
        }
        name.push(byte);
    }
    (!name.is_empty()).then_some(name)
}

/// The client ID in `appId eq '…'` in lower case.
fn client_filter(filter: &[u8]) -> Option<String> {
    static FORM: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new("^appId eq '([0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12})'$")
            .expect("valid pattern")
    });
    let found = FORM.captures(std::str::from_utf8(filter).ok()?)?;
    Some(found[1].to_ascii_lowercase())
}

/// Known fields without a repetition.
pub(super) fn selection(fields: &[u8], known: impl Fn(&str) -> bool) -> Option<Selection> {
    let mut selected = Selection::new();
    for field in std::str::from_utf8(fields).ok()?.split(',') {
        if !known(field) || !selected.insert(field.into()) {
            return None;
        }
    }
    Some(selected)
}

/// The options of one read of applications or service principals.
#[derive(Default)]
pub(super) struct Options {
    pub name: Option<Vec<u8>>,
    pub client: Option<String>,
    pub selected: Option<Selection>,
}

impl Options {
    /// Only a collection has a filter.
    pub fn parse(query: &str, collection: bool, known: &[&str]) -> Option<Self> {
        let mut options = Self::default();
        for (key, value) in parameters(query)? {
            match key.as_str() {
                SELECT => {
                    options.selected = Some(selection(&value, |field| known.contains(&field))?);
                }
                FILTER if collection => {
                    options.name = name_filter(&value);
                    if options.name.is_none() {
                        options.client = Some(client_filter(&value)?);
                    }
                }
                _ => return None,
            }
        }
        Some(options)
    }

    pub fn matches(&self, client: &str, name: &str) -> bool {
        self.client.as_deref().is_none_or(|c| c == client)
            && self.name.as_deref().is_none_or(|n| n == name.as_bytes())
    }
}

/// Projects one object. `defaults` apply without $select.
pub(super) fn pick(object: &Fields, query: &Query, defaults: &[&str]) -> Option<Fields> {
    let known = |field: &str| object.contains_key(field);
    let selected = match query.get(SELECT) {
        Some(fields) => selection(fields, known)?,
        None => defaults.iter().map(|field| (*field).into()).collect(),
    };
    Some(
        object
            .iter()
            .filter(|(name, _)| selected.contains(**name))
            .map(|(name, item)| (*name, item.clone()))
            .collect(),
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn filters_compare_one_value() {
        let options = |query| Options::parse(query, true, &["id"]);
        let name = options("$filter=displayName+eq+'A''s'").unwrap();
        assert!(name.matches("x", "A's") && !name.matches("x", "A"));
        let client = options("$filter=appId eq 'ABCDEF01-0000-4000-8000-000000000000'").unwrap();
        assert!(client.matches("abcdef01-0000-4000-8000-000000000000", "x"));
        for refused in [
            "$filter=displayName eq 'a'b'",
            "$filter=displayName eq ''",
            "$filter=displayName eq '",
            "$filter=appId eq 'x'",
            "$select=id,id",
            "$select=",
            "$top=1",
        ] {
            assert!(options(refused).is_none(), "{refused}");
        }
        assert!(Options::parse("$filter=displayName eq 'a'", false, &[]).is_none());
    }
}
