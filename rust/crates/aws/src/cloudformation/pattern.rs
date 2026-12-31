//! Regex engine for CloudFormation AllowedPattern constraints.
use tenka_sim_rules::cfn::parameters::Pattern;
pub(super) struct Regex(regex::Regex);
impl Pattern for Regex {
    fn escape(literal: &str) -> String {
        regex::escape(literal)
    }
    fn compile(translated: &str) -> Option<Self> {
        regex::RegexBuilder::new(translated)
            .octal(true)
            .nest_limit(1000)
            .build()
            .ok()
            .map(Self)
    }
    fn is_match(&self, text: &str) -> bool {
        self.0.is_match(text)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tenka_sim_rules::cfn::{Object, Value, parameters};
    type Strings = std::collections::BTreeMap<String, String>;
    fn check(defs: &Object, supplied: &Strings, required: bool) -> Result<Strings, String> {
        parameters::check::<Regex>(defs, supplied, required)
    }
    fn compile(s: &str) -> Option<Regex> {
        parameters::compile_pattern::<Regex>(s)
    }
    fn s(text: &str) -> Value {
        Value::String(text.into())
    }
    fn one(entries: &[(&str, Value)]) -> Object {
        Object::from([(
            "Input".into(),
            Value::Object(
                entries
                    .iter()
                    .map(|(k, v)| ((*k).into(), v.clone()))
                    .collect(),
            ),
        )])
    }
    #[test]
    fn constraints_are_byte_based_and_defaults_checked_even_if_overridden() {
        let defs = one(&[
            ("Type", s("String")),
            ("Default", s("界")),
            ("MaxLength", s("2")),
        ]);
        let supplied = Strings::from([("Input".into(), "ok".into())]);
        assert_eq!(
            check(&defs, &supplied, true).unwrap_err(),
            "parameter Input: default violates constraints"
        );
        let defs = one(&[
            ("Type", s("String")),
            ("AllowedPattern", s("^tc-[a-z0-9]+(-[a-z0-9]+)+$")),
        ]);
        assert!(check(&defs, &Strings::new(), false).unwrap().is_empty());
        assert!(check(&defs, &Strings::new(), true).is_err());
        assert!(!check(&defs, &supplied, true).unwrap_err().contains("ok"));
        let supplied = Strings::from([("Input".into(), "tc-work-1".into())]);
        assert_eq!(check(&defs, &supplied, true).unwrap(), supplied);
    }
    #[test]
    fn anchored_patterns_and_ascii_perl_classes() {
        assert!(compile(r"\d{2}").unwrap().is_match("12"));
        assert!(!compile(r"\d{2}").unwrap().is_match("１２"));
        assert!(!compile(r"abc|xyz").unwrap().is_match("abcd"));
        assert!(compile(r"\Qabc").is_none());
        assert!(compile(r"\Q(a+b)\E").unwrap().is_match("(a+b)"));
        assert!(compile(r"\bABC\b").unwrap().is_match("ABC"));
        for (pattern, literal) in [
            (r"\p{Greek}", "Ω"),
            ("[[]", "["),
            ("[[:alpha:]]+", "x"),
            ("x{01}", "x{01}"),
            ("a+?", "aaa"),
            ("[a&&b]", "&"),
        ] {
            assert!(compile(pattern).unwrap().is_match(literal), "{pattern}");
        }
        for invalid in ["a++", "[", r"(a)\1", "x{1001}", "(?x)ok"] {
            assert!(compile(invalid).is_none());
        }
    }
}
