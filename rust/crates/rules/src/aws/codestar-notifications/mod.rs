//! Notification metadata selection and filters.
use alloc::{
    collections::{BTreeMap, BTreeSet},
    string::String,
};

pub type Groups = BTreeMap<String, BTreeSet<String>>;
pub fn groups(filters: impl ExactSizeIterator<Item = (String, String)>) -> Option<Groups> {
    if filters.len() > 10 {
        return None;
    }
    let mut groups = Groups::new();
    for (name, value) in filters {
        if value.is_empty()
            || !matches!(
                name.as_str(),
                "RESOURCE" | "CREATED_BY" | "EVENT_TYPE_ID" | "TARGET_ADDRESS"
            )
        {
            return None;
        }
        groups.entry(name).or_default().insert(value);
    }
    Some(groups)
}
pub fn valid_arn(arn: &str, prefix: &str) -> bool {
    arn.strip_prefix(prefix).is_some_and(|id| {
        id.len() == 40
            && id
                .bytes()
                .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
    })
}
