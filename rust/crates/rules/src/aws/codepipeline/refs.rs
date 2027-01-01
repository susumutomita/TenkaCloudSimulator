//! Which branches and tags of a repository start a pipeline.
use alloc::{string::String, vec, vec::Vec};

#[derive(Debug)]
enum Part {
    Char(char),
    /// `?`: one character other than a slash.
    One,
    /// `*`: any text without a slash.
    Inside,
    /// `**`: any text.
    Any,
    /// `{a,b}`
    Either(Vec<Vec<Part>>),
}

/// A filter pattern of a trigger.
#[derive(Debug)]
pub struct Pattern(Vec<Part>);

impl Pattern {
    /// None for a pattern that uses anything but `*`, `**`, `?` and `{a,b}`.
    pub fn parse(text: &str) -> Option<Self> {
        // The alternatives of each open brace, below them the pattern itself.
        let mut open = vec![vec![Vec::new()]];
        let mut chars = text.chars().peekable();
        while let Some(c) = chars.next() {
            let part = match c {
                '*' if chars.next_if_eq(&'*').is_some() => Part::Any,
                '*' => Part::Inside,
                '?' => Part::One,
                '{' => {
                    open.push(vec![Vec::new()]);
                    continue;
                }
                ',' if open.len() > 1 => {
                    open.last_mut()?.push(Vec::new());
                    continue;
                }
                '}' if open.len() > 1 => Part::Either(open.pop()?),
                '[' | ']' | '\\' | '}' => return None,
                other => Part::Char(other),
            };
            open.last_mut()?.last_mut()?.push(part);
        }
        match <[_; 1]>::try_from(open) {
            Ok([mut whole]) => whole.pop().map(Self),
            Err(_) => None,
        }
    }

    pub fn matches(&self, name: &str) -> bool {
        let name: Vec<char> = name.chars().collect();
        let mut at = vec![false; name.len() + 1];
        at[0] = true;
        follow(&self.0, &name, at)[name.len()]
    }
}

/// The places after the parts, from the places before them. This keeps the
/// work bounded for a pattern with many wildcards.
fn follow(parts: &[Part], name: &[char], mut at: Vec<bool>) -> Vec<bool> {
    for part in parts {
        let mut next = vec![false; at.len()];
        match part {
            Part::Either(choices) => {
                for choice in choices {
                    for (place, reached) in follow(choice, name, at.clone()).iter().enumerate() {
                        next[place] |= reached;
                    }
                }
            }
            Part::Inside | Part::Any => {
                for place in 0..at.len() {
                    let crossed = place > 0
                        && next[place - 1]
                        && (matches!(part, Part::Any) || name[place - 1] != '/');
                    next[place] = at[place] || crossed;
                }
            }
            Part::Char(_) | Part::One => {
                for (place, c) in name.iter().enumerate() {
                    next[place + 1] = at[place]
                        && match part {
                            Part::Char(wanted) => c == wanted,
                            _ => *c != '/',
                        };
                }
            }
        }
        at = next;
    }
    at
}

/// Selects the names of branches or tags. Excludes win over includes.
#[derive(Debug, Default)]
pub struct Filter {
    pub includes: Vec<Pattern>,
    pub excludes: Vec<Pattern>,
}
impl Filter {
    fn matches(&self, name: &str) -> bool {
        let has = |list: &[Pattern]| list.iter().any(|pattern| pattern.matches(name));
        !has(&self.excludes) && (self.includes.is_empty() || has(&self.includes))
    }
}

/// The refs that start a pipeline: the branch of the source action, or those
/// that a filter of a trigger selects.
#[derive(Debug, Default)]
pub struct Watched {
    pub branch: String,
    pub branches: Vec<Filter>,
    pub tags: Vec<Filter>,
}
impl Watched {
    pub fn starts(&self, name: &str) -> bool {
        let matches =
            |filters: &[Filter], name: &str| filters.iter().any(|filter| filter.matches(name));
        if let Some(tag) = name.strip_prefix("refs/tags/") {
            return matches(&self.tags, tag);
        }
        name.strip_prefix("refs/heads/").is_some_and(|branch| {
            (!self.branch.is_empty() && branch == self.branch) || matches(&self.branches, branch)
        })
    }
}

#[test]
fn patterns() {
    for (pattern, yes, no) in [
        ("v*", &["v", "v1.0"][..], &["v1/a", "w"][..]),
        ("feature/**", &["feature/", "feature/a/b"], &["feature"]),
        (
            "{fix,hot}-?",
            &["fix-1", "hot-é"],
            &["hot-12", "hot-/", "-1"],
        ),
        ("a{b,{c,}d}e", &["abe", "acde", "ade"], &["ae", "abde"]),
        ("a,b.c", &["a,b.c"], &["a", "a,bxc"]),
        ("**/*x**", &["a/b/xx", "/x/"], &["x"]),
        ("", &[""], &["a"]),
    ] {
        let parsed = Pattern::parse(pattern).expect(pattern);
        assert!(yes.iter().all(|name| parsed.matches(name)), "{pattern}");
        assert!(!no.iter().any(|name| parsed.matches(name)), "{pattern}");
    }
    for bad in ["[a]", "a]", "\\*", "{a", "a}", "{a}}"] {
        assert!(Pattern::parse(bad).is_none(), "{bad}");
    }
    let long = "*a".repeat(120);
    assert!(
        !Pattern::parse(&long)
            .unwrap()
            .matches(&"a".repeat(200).replace("aa", "ab/"))
    );
}

#[test]
fn excludes_win() {
    let parse = |text| Pattern::parse(text).unwrap();
    let watched = Watched {
        branch: "main".into(),
        branches: Vec::new(),
        tags: vec![Filter {
            includes: vec![parse("v*")],
            excludes: vec![parse("v*-rc")],
        }],
    };
    assert!(watched.starts("refs/heads/main") && watched.starts("refs/tags/v2"));
    for other in ["refs/heads/other", "refs/tags/v3-rc", "refs/tags/x", "main"] {
        assert!(!watched.starts(other), "{other}");
    }
    let all = Watched {
        branches: vec![Filter::default()],
        ..Watched::default()
    };
    assert!(all.starts("refs/heads/a/b") && !all.starts("refs/tags/a"));
}
