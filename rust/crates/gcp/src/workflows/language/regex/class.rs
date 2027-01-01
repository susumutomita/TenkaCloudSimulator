//! Sets of characters, as pairs of their first and last ones. This follows
//! regexp/syntax of Go, Copyright 2011 The Go Authors, BSD-3-Clause.
use regex_syntax::{
    Parser,
    hir::{Class, ClassUnicode, ClassUnicodeRange, HirKind},
};

pub type Set = Vec<u32>;
pub const LAST: u32 = 0x10FFFF;

/// Sorts a set and joins what touches.
pub fn clean(set: Set) -> Set {
    let mut pairs: Vec<(u32, u32)> = set
        .as_chunks::<2>()
        .0
        .iter()
        .map(|p| (p[0], p[1]))
        .collect();
    pairs.sort_unstable_by_key(|(lo, hi)| (*lo, u32::MAX - hi));
    let mut out = Set::with_capacity(set.len());
    for (lo, hi) in pairs {
        match out.last_mut() {
            Some(last) if lo <= *last + 1 => *last = hi.max(*last),
            _ => out.extend([lo, hi]),
        }
    }
    out
}
/// The other characters of a clean set.
pub fn negate(set: &[u32]) -> Set {
    let (mut out, mut next) = (Set::new(), 0);
    for pair in set.as_chunks::<2>().0 {
        if next < pair[0] {
            out.extend([next, pair[0] - 1]);
        }
        next = pair[1] + 1;
    }
    if next <= LAST {
        out.extend([next, LAST]);
    }
    out
}

fn pairs(class: &ClassUnicode) -> Set {
    let each = class.ranges().iter();
    each.flat_map(|r| [u32::from(r.start()), u32::from(r.end())])
        .collect()
}
/// A set with the other cases of its characters.
pub fn fold(set: &[u32]) -> Set {
    // A surrogate is no character and has no cases.
    let parts = set.as_chunks::<2>().0.iter().flat_map(|p| {
        let split = [(p[0], p[1].min(0xD7FF)), (p[0].max(0xE000), p[1])];
        split.into_iter().filter(|(lo, hi)| lo <= hi)
    });
    let ranges = parts.filter_map(|(lo, hi)| {
        Some(ClassUnicodeRange::new(
            char::from_u32(lo)?,
            char::from_u32(hi)?,
        ))
    });
    let mut class = ClassUnicode::new(ranges);
    class.case_fold_simple();
    clean([set, &pairs(&class)].concat())
}
/// A character with its other cases.
pub fn cases(c: u32) -> Vec<u32> {
    let set = fold(&[c, c]);
    set.as_chunks::<2>()
        .0
        .iter()
        .flat_map(|p| p[0]..=p[1])
        .collect()
}

/// The sets of \d, \s and \w, and of names such as [:alpha:].
pub fn group(name: &str) -> Option<&'static [u32]> {
    Some(match name {
        "d" | "digit" => &[0x30, 0x39],
        "s" => &[0x9, 0xA, 0xC, 0xD, 0x20, 0x20],
        "w" | "word" => &[0x30, 0x39, 0x41, 0x5A, 0x5F, 0x5F, 0x61, 0x7A],
        "alnum" => &[0x30, 0x39, 0x41, 0x5A, 0x61, 0x7A],
        "alpha" => &[0x41, 0x5A, 0x61, 0x7A],
        "ascii" => &[0, 0x7F],
        "blank" => &[0x9, 0x9, 0x20, 0x20],
        "cntrl" => &[0, 0x1F, 0x7F, 0x7F],
        "graph" => &[0x21, 0x7E],
        "lower" => &[0x61, 0x7A],
        "print" => &[0x20, 0x7E],
        "punct" => &[0x21, 0x2F, 0x3A, 0x40, 0x5B, 0x60, 0x7B, 0x7E],
        "space" => &[0x9, 0xD, 0x20, 0x20],
        "upper" => &[0x41, 0x5A],
        "xdigit" => &[0x30, 0x39, 0x41, 0x46, 0x61, 0x66],
        _ => return None,
    })
}

/// The set of a category or a script of Unicode.
pub fn property(name: &str) -> Option<Set> {
    let name: String = name
        .chars()
        .filter(|c| !matches!(c, '_' | '-' | ' '))
        .map(|c| c.to_ascii_lowercase())
        .collect();
    match name.as_str() {
        "any" => return Some(vec![0, LAST]),
        "ascii" => return Some(vec![0, 0x7F]),
        "assigned" => return property("cn").map(|set| negate(&set)),
        "cs" | "surrogate" => return Some(vec![0xD800, 0xDFFF]),
        _ if !name.chars().all(|c| c.is_ascii_alphanumeric()) => return None,
        _ => {}
    }
    // The short names of scripts are not in Go.
    let short = name.len() == 4
        && ![
            "ahom", "cham", "kawi", "lisu", "miao", "mark", "modi", "newa", "thai", "toto",
        ]
        .contains(&name.as_str());
    let kinds: &[&str] = if short { &["gc"] } else { &["gc", "sc"] };
    kinds.iter().find_map(|kind| {
        let hir = Parser::new().parse(&format!(r"\p{{{kind}={name}}}")).ok()?;
        match hir.into_kind() {
            HirKind::Class(Class::Unicode(class)) => Some(pairs(&class)),
            HirKind::Literal(text) => {
                let c = std::str::from_utf8(&text.0).ok()?.chars().next()?;
                Some(vec![c.into(), c.into()])
            }
            _ => None,
        }
    })
}
