//! Go's serveQuery uses the media type even if MIME parameter parsing fails.
//! A conflicting duplicate is different: ParseMediaType clears the type.
use std::collections::BTreeMap;
const SPECIAL: &str = r#"()<>@,;:\"/[]?="#;
const MEDIA: &str = "application/x-www-form-urlencoded";
fn token(s: &str) -> Option<(&str, &str)> {
    let n = s
        .find(|c: char| !c.is_ascii_graphic() || SPECIAL.contains(c))
        .unwrap_or(s.len());
    (n > 0).then(|| s.split_at(n))
}
pub(crate) fn parameter(s: &str) -> Option<(String, String, &str)> {
    let (key, tail) = token(s.trim_start().strip_prefix(';')?.trim_start())?;
    let key = key.to_ascii_lowercase();
    let value = tail.trim_start().strip_prefix('=')?.trim_start();
    if let Some(quoted) = value.strip_prefix('"') {
        let mut chars = quoted.char_indices().peekable();
        let mut out = String::new();
        while let Some((i, c)) = chars.next() {
            match c {
                '"' => return Some((key, out, &quoted[i + 1..])),
                '\\' if chars.peek().is_some_and(|(_, ch)| SPECIAL.contains(*ch)) => {
                    out.push(chars.next()?.1)
                }
                _ => out.push(c),
            }
        }
        None
    } else {
        let (v, rest) = token(value)?;
        Some((key, v.into(), rest))
    }
}
pub(super) fn matches(raw: &[u8]) -> bool {
    let s = String::from_utf8_lossy(raw);
    let (base, mut rest) = s.split_at(s.find(';').unwrap_or(s.len()));
    if !base.trim().eq_ignore_ascii_case(MEDIA) {
        return false;
    }
    let mut seen = BTreeMap::new();
    while let Some((name, value, tail)) = parameter(rest) {
        if seen.get(&name).is_some_and(|previous| previous != &value) {
            return false;
        }
        seen.insert(name, value);
        rest = tail;
    }
    true
}
