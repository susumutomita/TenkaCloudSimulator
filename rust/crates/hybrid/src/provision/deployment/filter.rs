//! Exclude and Include.
use super::{Alive, BucketDeployment, each, refuse};
use crate::provision::error::{Result, Word};

/// A part of a pattern of Python's fnmatch.
enum Part {
    /// It also matches a slash.
    Star,
    Any,
    Char(char),
    Set {
        negated: bool,
        ranges: Vec<(char, char)>,
    },
}

struct Glob(Vec<Part>);

impl Glob {
    /// None for a range that ends before it starts.
    fn new(pattern: &str) -> Option<Self> {
        let mut parts = Vec::new();
        let mut rest = pattern.chars();
        while let Some(char) = rest.next() {
            parts.push(match char {
                '*' => Part::Star,
                '?' => Part::Any,
                '[' => match set(rest.as_str()) {
                    Some((set, after)) => {
                        rest = after.chars();
                        read_set(set)?
                    }
                    None => Part::Char('['),
                },
                char => Part::Char(char),
            });
        }
        Some(Self(parts))
    }

    fn matches(&self, name: &[char]) -> bool {
        let (mut at, mut part) = (0, 0);
        // Where the last star began, and what follows it.
        let mut star = None;
        while at < name.len() {
            match self.0.get(part) {
                Some(Part::Star) => {
                    part += 1;
                    star = Some((at, part));
                }
                Some(found) if found.holds(name[at]) => {
                    at += 1;
                    part += 1;
                }
                _ => {
                    let Some((start, after)) = star else {
                        return false;
                    };
                    star = Some((start + 1, after));
                    (at, part) = (start + 1, after);
                }
            }
        }
        self.0[part..].iter().all(|part| matches!(part, Part::Star))
    }
}

impl Part {
    fn holds(&self, char: char) -> bool {
        match self {
            Self::Star | Self::Any => true,
            Self::Char(own) => *own == char,
            Self::Set { negated, ranges } => {
                ranges
                    .iter()
                    .any(|(low, high)| (low..=high).contains(&&char))
                    != *negated
            }
        }
    }
}

/// The text of a set and what follows it. A bracket directly after the opening is part of
/// the set.
fn set(text: &str) -> Option<(&str, &str)> {
    let inner = text.strip_prefix('!').unwrap_or(text);
    let inner = inner.strip_prefix(']').unwrap_or(inner);
    let start = text.len() - inner.len();
    let end = start + inner.find(']')?;
    Some((&text[..end], &text[end + 1..]))
}

fn read_set(text: &str) -> Option<Part> {
    let inner = text.strip_prefix('!');
    let chars: Vec<_> = inner.unwrap_or(text).chars().collect();
    let mut ranges = Vec::new();
    let mut rest = chars.as_slice();
    while let [low, after @ ..] = rest {
        rest = match after {
            ['-', high, after @ ..] => {
                ranges.push((*low, *high));
                after
            }
            _ => {
                ranges.push((*low, *low));
                after
            }
        };
    }
    let valid = ranges.iter().all(|(low, high)| low <= high);
    let negated = inner.is_some();
    valid.then_some(Part::Set { negated, ranges })
}

fn globs(alive: Alive, field: &'static str, patterns: &[String]) -> Result<Vec<Glob>> {
    let mut found = Vec::new();
    each(alive, patterns, |pattern| {
        if pattern.starts_with('/') {
            return refuse(
                Word::from(field),
                "a pattern that starts with a slash is not supported",
            );
        }
        match Glob::new(pattern) {
            Some(glob) => found.push(glob),
            None => return refuse(Word::from(field), "unsupported pattern"),
        }
        Ok(())
    })?;
    Ok(found)
}

pub(super) struct Filter<'a> {
    alive: Alive<'a>,
    exclude: Vec<Glob>,
    include: Vec<Glob>,
}

impl BucketDeployment {
    /// Applies Exclude, then Include, as `aws s3 sync` does: the last pattern that
    /// matches decides. The command puts the folder with the files and the destination
    /// before each pattern and compares whole paths. So a pattern selects the same names
    /// in both places only if it does not replace them, and if the destination has no
    /// pattern itself.
    pub(super) fn filter<'a>(&self, alive: Alive<'a>) -> Result<Filter<'a>> {
        if !(self.exclude.is_empty() && self.include.is_empty())
            && self.destination_bucket_key_prefix.contains(['*', '?', '['])
        {
            return refuse(
                "DestinationBucketKeyPrefix",
                "a prefix with *, ? or [ is not supported together with Exclude or Include",
            );
        }
        Ok(Filter {
            alive,
            exclude: globs(alive, "Exclude", &self.exclude)?,
            include: globs(alive, "Include", &self.include)?,
        })
    }
}

impl Filter<'_> {
    pub fn selects(&self, name: &str) -> Result<bool> {
        let name: Vec<_> = name.chars().collect();
        Ok(!self.any(&self.exclude, &name)? || self.any(&self.include, &name)?)
    }

    fn any(&self, globs: &[Glob], name: &[char]) -> Result<bool> {
        let mut found = false;
        each(self.alive, globs, |glob| {
            found = found || glob.matches(name);
            Ok(())
        })?;
        Ok(found)
    }
}
