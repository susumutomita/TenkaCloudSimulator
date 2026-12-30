//! Ordered Redis access rules and binary glob matching.
use super::command::{self, COMMANDS, Command};
use std::collections::BTreeSet;
#[cfg(test)]
mod tests;

pub(super) const CATEGORIES: &[&str] = &[
    "keyspace",
    "read",
    "write",
    "set",
    "sortedset",
    "list",
    "hash",
    "string",
    "bitmap",
    "hyperloglog",
    "geo",
    "stream",
    "pubsub",
    "admin",
    "fast",
    "slow",
    "blocking",
    "dangerous",
    "connection",
    "transaction",
    "scripting",
];

#[derive(Clone, Debug, Default)]
pub struct Access {
    pub on: bool,
    all: bool,
    patterns: Vec<Vec<u8>>,
    commands: BTreeSet<&'static str>,
}

impl Access {
    pub fn full() -> Self {
        Self {
            on: true,
            all: true,
            commands: COMMANDS.iter().map(|c| c.name).collect(),
            patterns: Vec::new(),
        }
    }

    pub fn parse(text: &str) -> Result<Self, String> {
        let mut access = Self::default();
        for rule in text.split_whitespace() {
            let word = command::lower(rule.as_bytes());
            let word = match word.as_str() {
                "on" | "off" => {
                    access.on = word == "on";
                    continue;
                }
                "allkeys" | "~*" => {
                    access.all = true;
                    continue;
                }
                "resetkeys" => {
                    access.all = false;
                    access.patterns.clear();
                    continue;
                }
                "allchannels" | "resetchannels" => continue,
                "allcommands" => "+@all",
                "nocommands" => "-@all",
                other => other,
            };
            let invalid = || {
                format!(
                    "the simulator does not evaluate the access rule {}",
                    crate::handover::quote(rule)
                )
            };
            let allow = match word.as_bytes()[0] {
                b'&' => continue,
                b'~' => {
                    access.patterns.push(rule.as_bytes()[1..].to_vec());
                    continue;
                }
                b'+' => true,
                b'-' => false,
                _ => return Err(invalid()),
            };
            let name = &word[1..];
            let category = name.strip_prefix('@');
            if name.contains('|')
                || category.is_some_and(|cat| cat != "all" && !CATEGORIES.contains(&cat))
            {
                return Err(invalid());
            }
            for cmd in COMMANDS {
                let covered = match category {
                    Some(cat) => cat == "all" || cmd.categories.contains(&cat),
                    None => cmd.name == name,
                };
                if covered {
                    if allow {
                        access.commands.insert(cmd.name);
                    } else {
                        access.commands.remove(cmd.name);
                    }
                }
            }
        }
        Ok(access)
    }

    pub fn refuses(
        &self,
        c: &Command,
        args: &[Vec<u8>],
        mut over: impl FnMut() -> bool,
    ) -> Option<String> {
        let name = args.first().map_or_else(String::new, |v| command::lower(v));
        if !self.commands.contains(name.as_str()) {
            return Some(format!(
                "NOPERM this user has no permissions to run the '{name}' command"
            ));
        }
        if !self.all {
            let mut allowed: Vec<_> = self.patterns.iter().map(|p| Matcher::new(p)).collect();
            for key in c.keys(args) {
                if !allowed.iter_mut().any(|m| m.matches(key, &mut over)) {
                    return Some("NOPERM No permissions to access a key".into());
                }
            }
        }
        None
    }
}

/// Reuse one matcher for all keys in a scan. Work is charged across calls.
pub struct Matcher<'a> {
    pattern: &'a [u8],
    steps: usize,
}
impl<'a> Matcher<'a> {
    pub fn new(pattern: &'a [u8]) -> Self {
        Self { pattern, steps: 0 }
    }
    pub fn matches(&mut self, text: &[u8], mut over: impl FnMut() -> bool) -> bool {
        let pattern = self.pattern;
        if text.is_empty() || pattern == b"*" {
            return pattern == text || pattern == b"*";
        }
        let (mut p, mut t) = (0, 0);
        let mut star = None;
        while t < text.len() {
            if pattern.get(p) == Some(&b'*') {
                p += 1;
                star = Some((p, t));
                continue;
            }
            let (width, ok) = one(&pattern[p..], text[t]);
            self.steps += width + 1;
            if self.steps > 4096 {
                self.steps = 0;
                if over() {
                    return false;
                }
            }
            if ok {
                p += width;
                t += 1;
            } else if let Some((resume, from)) = &mut star {
                *from += 1;
                p = *resume;
                t = *from;
            } else {
                return false;
            }
        }
        pattern[p..].iter().all(|&b| b == b'*')
    }
}

fn one(pattern: &[u8], b: u8) -> (usize, bool) {
    match pattern {
        [] => return (0, false),
        [b'?', ..] => return (1, true),
        [b'\\', next, ..] => return (2, *next == b),
        [b'[', ..] => {}
        [first, ..] => return (1, *first == b),
    }
    let negated = pattern.get(1) == Some(&b'^');
    let mut i = if negated { 2 } else { 1 };
    let mut found = false;
    while i < pattern.len() && pattern[i] != b']' {
        match &pattern[i..] {
            [b'\\', escaped, ..] => {
                found |= *escaped == b;
                i += 2;
            }
            // A closing bracket can itself be the upper end of a range.
            [a, b'-', z, ..] => {
                found |= (*a.min(z)..=*a.max(z)).contains(&b);
                i += 3;
            }
            [first, ..] => {
                found |= *first == b;
                i += 1;
            }
            [] => break,
        }
    }
    ((i + 1).min(pattern.len()), found != negated)
}
