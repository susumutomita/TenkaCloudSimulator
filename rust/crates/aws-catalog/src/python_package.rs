//! Names and versions of Python packages, for the services that compare them.
use regex::Regex;
use std::sync::LazyLock;

/// A longer text is not a version.
const LIMIT: usize = 128;

fn compiled(pattern: &str) -> Regex {
    Regex::new(pattern).expect("package pattern")
}

/// <https://peps.python.org/pep-0508/#names>
static NAME: LazyLock<Regex> =
    LazyLock::new(|| compiled(r"^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?$"));
static SEPARATORS: LazyLock<Regex> = LazyLock::new(|| compiled(r"[-_.]+"));
/// Appendix B of <https://peps.python.org/pep-0440/>, on lower-case text.
static VERSION: LazyLock<Regex> = LazyLock::new(|| {
    compiled(concat!(
        r"^v?(?:([0-9]+)!)?([0-9]+(?:\.[0-9]+)*)",
        r"(?:[-_.]?(a|b|c|rc|alpha|beta|pre|preview)[-_.]?([0-9]*))?",
        r"(?:-([0-9]+)|[-_.]?(post|rev|r)[-_.]?([0-9]*))?",
        r"(?:[-_.]?(dev)[-_.]?([0-9]*))?(?:\+([a-z0-9]+(?:[-_.][a-z0-9]+)*))?$"
    ))
});

/// Whether this is a bare package name, without extras or versions.
pub fn is_name(text: &str) -> bool {
    NAME.is_match(text)
}

/// The form of a name that PEP 503 compares.
pub fn normalized(name: &str) -> String {
    SEPARATORS.replace_all(name, "-").to_lowercase()
}

/// Digits that compare as text in the order of their numbers.
pub fn number(digits: &str) -> String {
    let digits = digits.trim_start_matches('0');
    format!("{:03}{digits}", digits.len())
}

/// A key in the order that PEP 440 gives the versions, or nothing for text that
/// is not a version. "" sorts before every other element and "~" after it.
pub fn version(text: &str) -> Option<Vec<String>> {
    if text.len() > LIMIT {
        return None;
    }
    let lower = text.trim().to_lowercase();
    let found = VERSION.captures(&lower)?;
    let part = |at: usize| found.get(at).map_or("", |part| part.as_str());
    let mut release = part(2).split('.').collect::<Vec<_>>();
    while release.len() > 1
        && release
            .last()
            .is_some_and(|n| n.trim_matches('0').is_empty())
    {
        release.pop();
    }
    let mut key = vec![number(part(1))];
    key.extend(release.into_iter().map(number));
    let post = if part(5).is_empty() && part(6).is_empty() {
        String::new()
    } else {
        number(&format!("{}{}", part(5), part(7)))
    };
    let dev = match part(8) {
        "" => "~".into(),
        _ => number(part(9)),
    };
    let pre = match part(3) {
        "" if post.is_empty() && dev != "~" => String::new(),
        "" => "~".into(),
        "alpha" => format!("a{}", number(part(4))),
        "beta" => format!("b{}", number(part(4))),
        "c" | "pre" | "preview" => format!("rc{}", number(part(4))),
        letter => format!("{letter}{}", number(part(4))),
    };
    key.extend([String::new(), pre, post, dev]);
    if !part(10).is_empty() {
        key.extend(SEPARATORS.split(part(10)).map(|local| {
            if local.bytes().all(|b| b.is_ascii_digit()) {
                format!("n{}", number(local))
            } else {
                format!("a{local}")
            }
        }));
    }
    Some(key)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn versions_follow_the_order_of_pep_440() {
        let ordered = [
            "1.0.dev1",
            "1.0a1",
            "1.0a2.dev3",
            "1.0a2",
            "1.0b1",
            "1.0rc1",
            "1.0",
            "1.0+abc",
            "1.0+5",
            "1.0.post1",
            "1.1.dev1",
            "1.1",
            "1.10",
            "1!0.1",
        ];
        for pair in ordered.windows(2) {
            assert!(version(pair[0]) < version(pair[1]), "{pair:?}");
        }
        for (one, same) in [
            ("1.0", "1.0.0"),
            ("v1.0-1", "1.0.post1"),
            ("1.0PRE", "1rc0"),
        ] {
            assert_eq!(version(one), version(same), "{one}");
        }
        assert_eq!(version("1.0-"), None);
        assert_eq!(version(&"1".repeat(LIMIT + 1)), None);
        assert_eq!(normalized("Typing__Extensions.x"), "typing-extensions-x");
        assert!(is_name("a.b") && !is_name("a[x]") && !is_name("-a"));
    }
}
