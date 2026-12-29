//! Decisions over decoded fields. No HTTP types or JSON decoding here.
use std::collections::{BTreeMap, BTreeSet};

pub fn text(fields: &[&str], entries: Vec<(String, String)>) -> Option<BTreeMap<String, String>> {
    let mut names: BTreeSet<_> = fields.iter().copied().collect();
    if names.len() != fields.len() || entries.len() != names.len() {
        return None;
    }
    let mut output = BTreeMap::new();
    for (name, text) in entries {
        if text.is_empty() || !names.remove(name.as_str()) {
            return None;
        }
        output.insert(name, text);
    }
    Some(output)
}

pub fn actor(
    temporary: bool,
    console_scoped: bool,
    cloud_credentials: bool,
    principals: usize,
) -> bool {
    !temporary && !console_scoped && !cloud_credentials && principals <= 1
}
