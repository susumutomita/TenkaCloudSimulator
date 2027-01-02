//! Admission and field checks for local exercise requests.
use alloc::{
    collections::{BTreeMap, BTreeSet},
    string::String,
    vec::Vec,
};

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

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::vec;

    #[test]
    fn require_each_name_exactly_once_without_normalizing_values() {
        let field = |k: &str, v: &str| (String::from(k), String::from(v));
        let names = ["title", "body"];
        let valid = vec![field("body", " 本文 "), field("title", "題")];
        let result = text(&names, valid.clone()).unwrap();
        assert_eq!(result["body"], " 本文 ");
        assert_eq!(result["title"], "題");
        assert!(text(&["title", "title"], valid).is_none());
        assert!(text(&[], vec![]).unwrap().is_empty());
        for invalid in [
            vec![field("title", "x")],
            vec![field("title", "x"), field("title", "y")],
            vec![field("title", "x"), field("Body", "y")],
            vec![field("title", "x"), field("body", "")],
            vec![field("title", "x"), field("body", "y"), field("other", "z")],
        ] {
            assert!(text(&names, invalid).is_none());
        }
    }

    #[test]
    fn local_actor_excludes_delegation_cloud_credentials_and_ambiguous_principals() {
        assert!(actor(false, false, false, 0));
        assert!(actor(false, false, false, 1));
        assert!(!actor(false, false, false, 2));
        assert!(!actor(true, false, false, 0));
        assert!(!actor(false, true, false, 0));
        assert!(!actor(false, false, true, 0));
    }
}
