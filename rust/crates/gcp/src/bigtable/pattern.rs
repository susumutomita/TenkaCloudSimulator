//! Regular expressions in filters. Bytes are Latin-1 characters for them, as in
//! Bigtable.
use regex::{Regex, RegexBuilder};
use regex_syntax::hir::{Class, HirKind};
use tenka_sim_rules::gcp::{bigtable::filter, re2};

/// The most instructions of an expression.
const MAX_PROGRAM: u64 = 1000;
/// The nesting of an expression of that size never ends the reading of it.
const NESTING: u32 = 5000;

pub struct Pattern {
    expression: Regex,
    cost: u64,
}

fn latin(text: &[u8]) -> String {
    text.iter().map(|b| char::from(*b)).collect()
}

/// The Unicode categories and scripts that Go knows.
fn property(name: &str) -> Option<(String, usize)> {
    let plain = |c: char| c.is_ascii_alphanumeric() || matches!(c, '_' | '-' | ' ');
    if !name.chars().all(plain) {
        return None;
    }
    let canonical: String = name.chars().filter(char::is_ascii_alphanumeric).collect();
    let canonical = canonical.to_ascii_lowercase();
    if matches!(canonical.as_str(), "any" | "assigned" | "ascii") {
        return Some((canonical, 1));
    }
    ["gc", "sc"].into_iter().find_map(|kind| {
        let name = format!("{kind}={name}");
        let hir = regex_syntax::parse(&format!("\\p{{{name}}}")).ok()?;
        match hir.kind() {
            HirKind::Class(Class::Unicode(class)) => Some((name, class.ranges().len())),
            _ => Some((name, 1)),
        }
    })
}

/// Reads an expression. None means that it is not valid.
fn read(text: &[u8]) -> Option<re2::Expression> {
    re2::read(&latin(text), property)
}

fn refusal(text: &[u8], why: &str) -> String {
    let text = tenka_sim_rules::gcp::rest::quoted_bytes(text, 64);
    format!("The regular expression {text} {why}")
}

/// Why an expression is refused.
pub fn check(text: &[u8]) -> Result<(), String> {
    match read(text) {
        None => Err(refusal(
            text,
            "is not valid or not supported by the simulator.",
        )),
        Some(found) if found.cost > MAX_PROGRAM => Err(refusal(
            text,
            "is too large for the simulator. Use smaller repetitions.",
        )),
        Some(_) => Ok(()),
    }
}

impl Pattern {
    /// The expression of a text that was checked before.
    pub fn new(text: &[u8]) -> Result<Self, String> {
        let found = read(text).ok_or("the expression was not checked")?;
        let expression = RegexBuilder::new(&format!("\\A(?:{})\\z", found.text))
            .nest_limit(NESTING)
            .build()
            .map_err(|error| error.to_string())?;
        Ok(Self {
            expression,
            cost: found.cost,
        })
    }
}

impl filter::Pattern for Pattern {
    fn cost(&self) -> u64 {
        self.cost
    }
    fn matches(&self, text: &[u8]) -> bool {
        self.expression.is_match(&latin(text))
    }
}
