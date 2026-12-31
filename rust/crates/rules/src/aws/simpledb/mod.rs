//! SimpleDB scopes, conditional writes and multi-valued item semantics.
//! https://docs.aws.amazon.com/AmazonSimpleDB/latest/DeveloperGuide/SDB_API_PutAttributes.html
mod select;
use alloc::{
    collections::{BTreeMap, BTreeSet},
    string::String,
    vec::Vec,
};
pub use select::{Plan, parse_select};

pub type Attributes = BTreeMap<String, Vec<String>>;
pub type Replace = BTreeMap<String, bool>;
pub type Result<T> = core::result::Result<T, &'static str>;
pub const INVALID: &str = "InvalidParameterValue";

pub fn valid_text(text: &str, empty: bool) -> bool {
    (empty || !text.is_empty()) && text.len() <= 1024
}
pub fn domain_name(name: &str) -> bool {
    (3..=255).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_.-".contains(&b))
}
pub fn scope(account: &str, region: &str) -> Result<()> {
    (valid_text(account, false) && valid_text(region, false))
        .then_some(())
        .ok_or(INVALID)
}
pub fn domain_scope(account: &str, region: &str, domain: &str) -> Result<()> {
    scope(account, region)?;
    domain_name(domain).then_some(()).ok_or(INVALID)
}
pub fn item_scope(account: &str, region: &str, domain: &str, item: &str) -> Result<()> {
    domain_scope(account, region, domain)?;
    valid_text(item, false).then_some(()).ok_or(INVALID)
}

#[derive(Debug, Default)]
pub struct Condition {
    pub name: String,
    pub value: String,
    pub absent: bool,
}
impl Condition {
    pub fn check(&self, current: &Attributes) -> Result<()> {
        match current.get(&self.name).map_or(&[][..], Vec::as_slice) {
            [] if self.absent => Ok(()),
            [] => Err("AttributeDoesNotExist"),
            [one] if !self.absent && one == &self.value => Ok(()),
            [_] => Err("ConditionalCheckFailed"),
            _ => Err("MultiValuedAttribute"),
        }
    }
}

pub fn validate_put(values: &Attributes, replace: &Replace) -> Result<()> {
    if values.is_empty()
        || replace.keys().any(|name| !values.contains_key(name))
        || values.iter().any(|(n, v)| {
            !valid_text(n, false) || v.is_empty() || v.iter().any(|s| !valid_text(s, true))
        })
    {
        return Err(INVALID);
    }
    Ok(())
}

pub fn merge(mut current: Attributes, input: &Attributes, replace: &Replace) -> Result<Attributes> {
    let before: usize = current.values().map(Vec::len).sum();
    for (key, values) in input {
        let entry = current.entry(key.clone()).or_default();
        if replace.get(key) == Some(&true) {
            entry.clear();
        }
        entry.extend_from_slice(values);
        entry.sort_unstable();
        entry.dedup();
    }
    // Legacy oversized items can shrink or stay the same size.
    let after: usize = current.values().map(Vec::len).sum();
    if after > 256 && after > before {
        return Err("NumberItemAttributesExceeded");
    }
    Ok(current)
}

#[derive(Default, Debug)]
pub struct Removals(BTreeMap<String, Option<BTreeSet<String>>>);
impl Removals {
    pub fn add(&mut self, name: &str, value: Option<&str>) {
        if let Some(value) = value {
            if let Some(set) = self
                .0
                .entry(name.into())
                .or_insert_with(|| Some(BTreeSet::new()))
            {
                set.insert(value.into());
            }
        } else {
            self.0.insert(name.into(), None);
        }
    }
    pub fn apply(&self, current: &mut Attributes) {
        if self.0.is_empty() {
            current.clear();
            return;
        }
        current.retain(|key, values| match self.0.get(key) {
            None => true,
            Some(None) => false,
            Some(Some(set)) => {
                values.retain(|v| !set.contains(v));
                !values.is_empty()
            }
        });
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::{string::ToString, vec};
    #[test]
    fn legacy_pair_limit_and_removal_precedence() {
        let old = Attributes::from([("a".into(), (0..257).map(|v| v.to_string()).collect())]);
        let condition = Condition {
            name: "a".into(),
            absent: true,
            ..Default::default()
        };
        assert_eq!(condition.check(&old), Err("MultiValuedAttribute"));
        let input = Attributes::from([("a".into(), vec!["new".into(), "new".into()])]);
        assert_eq!(
            merge(old.clone(), &input, &Replace::new()),
            Err("NumberItemAttributesExceeded")
        );
        let mut item = merge(old, &input, &Replace::from([("a".into(), true)])).unwrap();
        assert_eq!(item["a"], ["new"]);
        let mut remove = Removals::default();
        remove.add("a", None);
        remove.add("a", Some("other"));
        remove.apply(&mut item);
        assert!(item.is_empty());
    }
}
