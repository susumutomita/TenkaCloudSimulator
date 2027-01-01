//! A bounded subset of OData filters for users: equality, `any` on a list,
//! parentheses, `and` and `or`. It ignores the case of a text.
use super::answer::{Fields, Item};
use regex::Regex;
use std::sync::LazyLock;
use tenka_sim_rules::policy::equal_fold;

const MAX_DEPTH: u8 = 8;

/// Whether one user matches a filter, or `None` for a filter that is not
/// supported. All operands have to be valid, also those that cannot change the
/// result.
pub(super) fn matches(filter: &str, user: &Fields) -> Option<bool> {
    let mut filter = Filter { rest: filter, user };
    let result = filter.expression(0)?;
    filter.rest.is_empty().then_some(result)
}

struct Filter<'a> {
    rest: &'a str,
    user: &'a Fields,
}

impl Filter<'_> {
    fn take(&mut self, prefix: &str) -> bool {
        match self.rest.strip_prefix(prefix) {
            Some(rest) => {
                self.rest = rest;
                true
            }
            None => false,
        }
    }

    fn expression(&mut self, depth: u8) -> Option<bool> {
        if depth > MAX_DEPTH {
            return None;
        }
        let mut result = false;
        loop {
            let mut term = self.atom(depth)?;
            while self.take(" and ") {
                term &= self.atom(depth)?;
            }
            result |= term;
            if !self.take(" or ") {
                return Some(result);
            }
        }
    }

    fn atom(&mut self, depth: u8) -> Option<bool> {
        static ANY: LazyLock<Regex> = LazyLock::new(|| {
            Regex::new(
                r"^(otherMails|proxyAddresses)/any\(([A-Za-z][A-Za-z0-9]*):([A-Za-z][A-Za-z0-9]*) eq '((?:[^']|'')*)'\)",
            )
            .expect("valid pattern")
        });
        static EQUALITY: LazyLock<Regex> = LazyLock::new(|| {
            Regex::new(r"^([A-Za-z]+) eq (?:'((?:[^']|'')*)'|(true|false))").expect("valid pattern")
        });
        if self.take("(") {
            let result = self.expression(depth + 1)?;
            return self.take(")").then_some(result);
        }
        if let Some(any) = ANY.captures(self.rest) {
            self.rest = &self.rest[any[0].len()..];
            let Some(Item::List(list)) = self.user.get(&any[1]) else {
                return None;
            };
            let wanted = unquote(&any[4]);
            return (any[2] == any[3]).then(|| list.iter().any(|item| same(item, &wanted)));
        }
        let equality = EQUALITY.captures(self.rest)?;
        self.rest = &self.rest[equality[0].len()..];
        match (
            self.user.get(&equality[1])?,
            equality.get(2),
            equality.get(3),
        ) {
            (item @ Item::Text(_), Some(text), _) => Some(same(item, &unquote(text.as_str()))),
            (Item::Flag(flag), _, Some(wanted)) => Some(*flag == (wanted.as_str() == "true")),
            _ => None,
        }
    }
}

fn unquote(text: &str) -> String {
    text.replace("''", "'")
}

fn same(item: &Item, wanted: &str) -> bool {
    matches!(item, Item::Text(text) if equal_fold(text, wanted))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn every_operand_has_to_be_valid() {
        let user = Fields::from([
            ("mail", "Rose's@x".into()),
            ("accountEnabled", true.into()),
            ("otherMails", ["a@x"].into_iter().collect()),
        ]);
        for (filter, expected) in [
            ("mail eq 'rose''S@x'", Some(true)),
            (
                "mail eq 'b' or mail eq 'rose''s@x' and accountEnabled eq true",
                Some(true),
            ),
            ("(mail eq 'b') or accountEnabled eq false", Some(false)),
            ("otherMails/any(m:m eq 'A@x')", Some(true)),
            ("otherMails/any(m:n eq 'a@x')", None),
            ("otherMails eq 'a@x'", None),
            ("mail/any(m:m eq 'x')", None),
            ("mail eq true", None),
            ("accountEnabled eq 'true'", None),
            ("accountEnabled eq true or unknown eq 'x'", None),
            ("mail eq 'x' more", None),
            ("(accountEnabled eq true", None),
            ("", None),
        ] {
            assert_eq!(matches(filter, &user), expected, "{filter}");
        }
        let nested = |n| format!("{}accountEnabled eq true{}", "(".repeat(n), ")".repeat(n));
        assert_eq!(matches(&nested(8), &user), Some(true));
        assert_eq!(matches(&nested(9), &user), None);
    }
}
