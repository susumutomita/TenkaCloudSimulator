//! Compare the catalog's full-string validators. Go supplies the original
//! expressions and the Go parser's expansion of shorthands and Unicode classes.
use std::collections::{BTreeMap, HashMap, VecDeque};
use std::io;

use anyhow::{Context, Result, ensure};
use regex::Regex;
use regex_automata::{Anchored, Input, MatchKind, hybrid::dfa::DFA};
use regex_syntax::hir::{Class, Hir, HirKind};
use serde::Serialize;

#[derive(Serialize)]
struct Finding {
    pattern: String,
    locations: Vec<String>,
    kind: &'static str,
    #[serde(skip_serializing_if = "Option::is_none")]
    witness: Option<String>,
}

fn ascii_only(hir: &Hir) -> bool {
    match hir.kind() {
        HirKind::Class(Class::Unicode(c)) => c.is_ascii(),
        HirKind::Class(Class::Bytes(c)) => c.is_ascii(),
        HirKind::Literal(l) => l.0.is_ascii(),
        k => k.subs().iter().all(ascii_only),
    }
}

// The expressions have outer start/end assertions. Search the combined
// automaton for an end-of-input state accepting just one of the patterns.
// Walk one representative per byte class, retaining a shortest witness.
fn difference(go: &str, raw: &str) -> Result<Option<String>> {
    let left = regex_syntax::parse(go)?;
    let right = regex_syntax::parse(raw)?;
    let boundaries = left.properties().look_set().contains_word_unicode()
        || right.properties().look_set().contains_word_unicode();
    // A word boundary is ASCII in Go. In an ASCII-only language its Unicode
    // and ASCII interpretations coincide, even at the start/end of input.
    ensure!(
        !boundaries || (ascii_only(&left) && ascii_only(&right)),
        "non-ASCII word boundary requires review"
    );
    if left == right {
        return Ok(None);
    }
    // Go factors alternatives (e.g. aws|aws-cn). Prove the differing,
    // assertion-free factors separately when a shared suffix has a large
    // repetition bound. A differing factor alone is never a witness.
    if let (HirKind::Concat(a), HirKind::Concat(b)) = (left.kind(), right.kind())
        && a.len() == b.len()
    {
        let mut same = true;
        for (x, y) in a.iter().zip(b) {
            if x == y {
                continue;
            }
            if !x.properties().look_set().is_empty()
                || !y.properties().look_set().is_empty()
                || search(&format!(r"\A(?:{x})\z"), &format!(r"\A(?:{y})\z"), false)?.is_some()
            {
                same = false;
                break;
            }
        }
        if same {
            return Ok(None);
        }
    }
    search(go, raw, boundaries)
}

fn search(go: &str, raw: &str, boundaries: bool) -> Result<Option<String>> {
    let dfa = DFA::builder()
        .configure(
            DFA::config()
                .match_kind(MatchKind::All)
                .unicode_word_boundary(boundaries)
                .cache_capacity(64 << 20)
                .minimum_cache_clear_count(Some(0)),
        )
        .build_many(&[go, raw])?;
    let mut cache = dfa.create_cache();
    let start = dfa.start_state_forward(&mut cache, &Input::new("").anchored(Anchored::Yes))?;
    let mut paths = HashMap::from([(start, (start, 0u8))]);
    let mut pending = VecDeque::from([start]);
    let classes = dfa.byte_classes();
    let alphabet: Vec<_> = (0..=if boundaries { 127u8 } else { 255u8 })
        .filter(|&b| b == 0 || classes.get(b) != classes.get(b - 1))
        .collect();
    while let Some(mut id) = pending.pop_front() {
        let end = dfa.next_eoi_state(&mut cache, id)?;
        ensure!(cache.clear_count() == 0, "automaton cache exhausted");
        if end.is_match() && dfa.match_len(&cache, end) == 1 {
            let mut bytes = vec![];
            while id != start {
                let (prev, byte) = paths[&id];
                bytes.push(byte);
                id = prev;
            }
            bytes.reverse();
            return Ok(Some(String::from_utf8(bytes)?));
        }
        for &byte in &alphabet {
            let next = dfa.next_state(&mut cache, id, byte)?;
            ensure!(
                cache.clear_count() == 0 && !next.is_quit(),
                "incomplete automaton"
            );
            if !next.is_dead()
                && let std::collections::hash_map::Entry::Vacant(entry) = paths.entry(next)
            {
                entry.insert((id, byte));
                pending.push_back(next);
            }
        }
    }
    Ok(None)
}

pub(crate) fn run() -> Result<()> {
    let patterns: BTreeMap<String, (String, Vec<String>)> =
        serde_json::from_reader(io::stdin().lock())?;
    let mut findings = vec![];
    for (pattern, (go, locations)) in patterns {
        let raw = format!("^(?:{pattern})$");
        let (kind, witness) = match (go.is_empty(), Regex::new(&raw)) {
            (true, Err(_)) => ("unsupported-both", None),
            (true, Ok(_)) => ("unsupported-go", None),
            (false, Err(_)) => ("unsupported-rust", None),
            (false, Ok(re)) => {
                let Some(s) =
                    difference(&go, &raw).with_context(|| format!("check {pattern:?}"))?
                else {
                    continue;
                };
                (
                    if re.is_match(&s) {
                        "rust-matches"
                    } else {
                        "go-matches"
                    },
                    Some(s),
                )
            }
        };
        findings.push(Finding {
            pattern,
            locations,
            kind,
            witness,
        });
    }
    serde_json::to_writer(io::stdout().lock(), &findings)?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn distinguishes_unicode_digits_but_not_factored_alternatives() -> Result<()> {
        let ascii = r"\A[0-9]+\z";
        let unicode = r"\A\d+\z";
        let witness = difference(ascii, unicode)?.context("missing Unicode witness")?;
        assert!(Regex::new(unicode)?.is_match(&witness));
        assert!(!Regex::new(ascii)?.is_match(&witness));
        assert_eq!(difference(r"\Aaws(?:-cn)?\z", r"\A(?:aws|aws-cn)\z")?, None);
        Ok(())
    }
}
