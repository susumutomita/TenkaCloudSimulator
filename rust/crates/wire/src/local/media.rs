//! Validate JSON media types as in mime.ParseMediaType. Values are ignored
//! except when the same parameter name occurs with conflicting values.
use std::collections::BTreeMap;
use tenka_sim_rules::policy::lower;

fn special(b: u8) -> bool {
    b"()<>@,;:\\\"/[]?=".contains(&b)
}

fn trim(mut bytes: &[u8]) -> &[u8] {
    // Inspect one rune at a time, including non-ASCII whitespace, without
    // revalidating the whole header for every parameter.
    while let Some(prefix) = bytes[..bytes.len().min(4)].utf8_chunks().next() {
        let Some(ch) = prefix
            .valid()
            .chars()
            .next()
            .filter(|ch| ch.is_whitespace())
        else {
            break;
        };
        bytes = &bytes[ch.len_utf8()..];
    }
    bytes
}

fn token(input: &[u8]) -> Option<(&[u8], &[u8])> {
    let len = input
        .iter()
        .take_while(|b| b.is_ascii_graphic() && !special(**b))
        .count();
    (len > 0).then(|| input.split_at(len))
}

fn value(input: &[u8]) -> Option<(Vec<u8>, &[u8])> {
    let Some(mut rest) = input.strip_prefix(b"\"") else {
        let (word, rest) = token(input)?;
        return Some((word.to_vec(), rest));
    };
    let mut out = Vec::new();
    while let Some((&ch, tail)) = rest.split_first() {
        rest = tail;
        match ch {
            b'"' => return Some((out, rest)),
            b'\r' | b'\n' => return None,
            b'\\' if tail.first().is_some_and(|b| special(*b)) => {
                out.push(tail[0]);
                rest = &tail[1..];
            }
            _ => out.push(ch),
        }
    }
    None
}

pub(super) fn json(bytes: &[u8]) -> Option<()> {
    let (base, mut rest) =
        bytes.split_at(bytes.iter().position(|b| *b == b';').unwrap_or(bytes.len()));
    if lower(std::str::from_utf8(base).ok()?.trim()) != "application/json" {
        return None;
    }
    let mut params = BTreeMap::new();
    while !rest.is_empty() {
        rest = trim(rest.strip_prefix(b";")?);
        if rest.is_empty() {
            break;
        }
        let (key, tail) = token(rest)?;
        let (val, tail) = value(trim(trim(tail).strip_prefix(b"=")?))?;
        let previous = params
            .entry(key.to_ascii_lowercase())
            .or_insert_with(|| val.clone());
        if *previous != val {
            return None;
        }
        rest = trim(tail);
    }
    Some(())
}
