//! CloudWatch Logs request selection and field rules.
use alloc::collections::BTreeMap;
pub mod lambda;
pub mod query;
pub mod store;
pub const LIMIT: usize = 8 << 20;
pub const PREFIX: &str = "Logs_20140328.";

pub fn matches(target: &[u8], service: &[u8], authorization: &str) -> bool {
    target.starts_with(PREFIX.as_bytes())
        || service == b"logs"
        || authorization
            .split_once("Credential=")
            .is_some_and(|(_, scope)| scope.split('/').nth(3) == Some("logs"))
}
pub fn valid_group(name: &str) -> bool {
    (1..=512).contains(&name.len())
        && name
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || b".-_/#".contains(&c))
}
pub fn valid_stream(name: &str) -> bool {
    !name.is_empty() && name.chars().count() <= 512 && !name.contains([':', '*', '\0'])
}
pub fn credential_allowed(auth: &str, region: &str) -> bool {
    if auth.is_empty() {
        return true;
    }
    let Some((_, rest)) = auth.split_once("Credential=") else {
        return false;
    };
    let mut parts = rest.split(',').next().unwrap_or_default().split('/');
    auth.starts_with("AWS4-HMAC-SHA256 ")
        && parts.next().is_some_and(|id| id.starts_with("TCSIM"))
        && parts.next().is_some()
        && parts.next() == Some(region)
        && parts.next() == Some("logs")
        && parts.next() == Some("aws4_request")
        && parts.next().is_none()
}

fn token(c: u8) -> bool {
    c.is_ascii_graphic() && !b"()<>@,;:\\\"/[]?=".contains(&c)
}
// Validate parameters as well as the media type. Quoted parameters may contain
// semicolons and escaped quotes. Conflicting repeats are ambiguous.
pub fn media_type(header: &str) -> bool {
    matches_media_type(header, "application/x-amz-json-1.1")
}
pub fn matches_media_type(header: &str, expected: &str) -> bool {
    media_parameters(header, expected).is_some()
}

pub fn media_parameters(
    header: &str,
    expected: &str,
) -> Option<BTreeMap<alloc::string::String, alloc::string::String>> {
    let (base, mut rest) = header.split_once(';').unwrap_or((header, ""));
    if !base.trim().eq_ignore_ascii_case(expected) {
        return None;
    }
    let mut seen = BTreeMap::new();
    while !rest.trim().is_empty() {
        let (key, value) = rest.trim_start().split_once('=')?;
        let key = key.trim_end().to_ascii_lowercase();
        if key.is_empty() || !key.bytes().all(token) {
            return None;
        }
        let value = value.trim_start();
        let (field, tail) = if let Some(q) = value.strip_prefix('"') {
            let mut escaped = false;
            let end = q.bytes().position(|c| {
                if escaped {
                    escaped = false;
                    false
                } else {
                    escaped = c == b'\\';
                    c == b'"'
                }
            });
            let end = end?;
            (&q[..end], &q[end + 1..])
        } else {
            let end = value.bytes().position(|b| !token(b)).unwrap_or(value.len());
            if end == 0 {
                return None;
            }
            value.split_at(end)
        };
        let mut chars = field.chars().peekable();
        let mut decoded = alloc::string::String::new();
        while let Some(c) = chars.next() {
            if c == '\\'
                && chars
                    .peek()
                    .is_some_and(|ch| "()<>@,;:\\\"/[]?=".contains(*ch))
            {
                if let Some(ch) = chars.next() {
                    decoded.push(ch);
                }
                continue;
            }
            decoded.push(c);
        }
        if seen.get(&key).is_some_and(|old| old != &decoded) {
            return None;
        }
        seen.insert(key, decoded);
        if tail.trim().is_empty() {
            break;
        }
        let next = tail.trim_start().strip_prefix(';')?;
        rest = next;
    }
    Some(seen)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn strict_parameters() {
        assert!(media_type("Application/X-Amz-Json-1.1; charset=\"utf-8\""));
        assert!(media_type("application/x-amz-json-1.1; boundary=\"a;b\";"));
        assert!(!media_type("application/x-amz-json-1.1; a=1; A=2"));
        assert!(media_type(
            r#"application/x-amz-json-1.1; a="x\;y"; a="x;y""#
        ));
        assert!(!media_type(
            r#"application/x-amz-json-1.1; a="x\ay"; a="xay""#
        ));
        assert!(!media_type("application/x-amz-json-1.1; broken"));
        assert!(!media_type("application/x-amz-json-1.1; a=\"open"));
    }
}
