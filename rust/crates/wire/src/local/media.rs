//! Validate local media types as in mime.ParseMediaType. Values are ignored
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
    (media_type(bytes, true)?.0 == "application/json").then_some(())
}

/// A malformed parameter and a well-formed non-form type have different
/// outcomes in the HTTP login handler.
pub fn form_media_type(bytes: &[u8]) -> Option<bool> {
    Some(media_type(bytes, false)?.0 == "application/x-www-form-urlencoded")
}

type Params = BTreeMap<String, Vec<u8>>;
type Parameter = (String, Vec<u8>);

/// The type in lower case and its parameters, as mime.ParseMediaType gives them.
pub fn content_type(value: &str) -> Option<(String, Params)> {
    media_type(value.as_bytes(), true).filter(|(kind, _)| !kind.is_empty())
}

fn media_type(bytes: &[u8], reject_conflicts: bool) -> Option<(String, Params)> {
    let (base, all) = parameters(bytes)?;
    let mut params = BTreeMap::new();
    for (key, val) in all {
        let previous = params.entry(key).or_insert_with(|| val.clone());
        if reject_conflicts && *previous != val {
            return None;
        }
    }
    Some((base, params))
}

/// The type or disposition in lower case, and each parameter as it was sent,
/// with its name in lower case. A caller that knows some names decides itself
/// what a repeated one means.
pub fn parameters(bytes: &[u8]) -> Option<(String, Vec<Parameter>)> {
    let (base, mut rest) =
        bytes.split_at(bytes.iter().position(|b| *b == b';').unwrap_or(bytes.len()));
    let base = lower(std::str::from_utf8(base).ok()?.trim());
    if base.is_empty() && !bytes.is_empty() {
        return None;
    }
    if !base.is_empty() {
        let (_, tail) = token(base.as_bytes())?;
        if !tail.is_empty() && !token(tail.strip_prefix(b"/")?)?.1.is_empty() {
            return None;
        }
    }
    let mut params = Vec::new();
    while !rest.is_empty() {
        rest = trim(rest.strip_prefix(b";")?);
        if rest.is_empty() {
            break;
        }
        let (key, tail) = token(rest)?;
        let (val, tail) = value(trim(trim(tail).strip_prefix(b"=")?))?;
        params.push((String::from_utf8_lossy(key).to_ascii_lowercase(), val));
        rest = trim(tail);
    }
    Some((base, params))
}

#[test]
fn form_parameters() {
    assert_eq!(form_media_type(b""), Some(false));
    assert_eq!(form_media_type(b"; charset=utf-8"), None);
    assert_eq!(
        form_media_type(br#"application/x-www-form-urlencoded; note="a;b""#),
        Some(true)
    );
    assert_eq!(
        form_media_type(b"application/x-www-form-urlencoded; charset="),
        None
    );
    assert_eq!(form_media_type(b"application/json"), Some(false));
}
