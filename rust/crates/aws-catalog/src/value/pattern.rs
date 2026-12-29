//! The pinned model constrains the set of cached expressions. Empty
//! expansions correspond to patterns rejected by Go's expression parser.
use regex::Regex;
use std::sync::{LazyLock, OnceLock};
static TABLE: &[(&str, &str)] = include!(concat!(env!("OUT_DIR"), "/patterns.rs"));
static CACHE: LazyLock<Vec<OnceLock<Option<Regex>>>> =
    LazyLock::new(|| (0..TABLE.len()).map(|_| OnceLock::new()).collect());
fn compile(pattern: &str) -> Option<Regex> {
    let Ok(i) = TABLE.binary_search_by_key(&pattern, |p| p.0) else {
        return Regex::new(&format!("^(?:{pattern})$")).ok();
    };
    CACHE[i]
        .get_or_init(|| {
            let expression = TABLE[i].1;
            if expression.is_empty() {
                return None;
            }
            Some(Regex::new(expression).expect("validated catalog regexp"))
        })
        .clone()
}
pub(super) fn matches(pattern: &str, text: &str) -> bool {
    compile(pattern).is_none_or(|r| r.is_match(text))
}
#[cfg(all(test, feature = "all-services"))]
mod tests {
    use super::*;
    #[test]
    fn matches_go_audit() {
        for (pattern, expression) in TABLE {
            assert_eq!(
                compile(pattern).is_none(),
                expression.is_empty(),
                "{pattern}"
            );
        }
        let mut count = 0;
        for row in include_str!("../../../../generated/catalog-patterns.jsonl").lines() {
            let v: serde_json::Value = serde_json::from_str(row).unwrap();
            let pattern = v["pattern"].as_str().unwrap();
            let r = compile(pattern);
            let kind = v["kind"].as_str().unwrap();
            assert_eq!(
                r.is_some(),
                !matches!(kind, "unsupported-both" | "unsupported-go"),
                "{pattern}"
            );
            if let Some(w) = v["witness"].as_str() {
                assert_eq!(r.unwrap().is_match(w), kind == "go-matches", "{pattern}");
            }
            count += 1;
        }
        assert_eq!(count, 697);
    }
}
