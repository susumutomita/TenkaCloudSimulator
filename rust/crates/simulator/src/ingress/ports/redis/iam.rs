//! Read a MemoryDB connect URL without its scheme. The issuing authority
//! verifies the signature, scope, session token and validity interval.
use super::{super::Signature, Row};
use std::{collections::BTreeMap, time::Duration};
fn decoded(s: &str) -> Option<String> {
    let bytes = s.as_bytes();
    for (i, &b) in bytes.iter().enumerate() {
        if b == b'%' && !bytes.get(i + 1..i + 3)?.iter().all(u8::is_ascii_hexdigit) {
            return None;
        }
    }
    Some(
        percent_encoding::percent_decode_str(&s.replace('+', " "))
            .decode_utf8()
            .ok()?
            .into_owned(),
    )
}
pub(super) fn authenticate<T>(
    row: &Row,
    name: &str,
    credential: &[u8],
    verify: impl FnOnce(Signature<'_>) -> Option<T>,
) -> Option<T> {
    let (host, query) = std::str::from_utf8(credential).ok()?.split_once("/?")?;
    if !host.eq_ignore_ascii_case(&row.name) || query.contains(';') {
        return None;
    }
    let mut values = BTreeMap::new();
    let mut signed = vec![];
    for pair in query.split('&') {
        if !pair.starts_with("X-Amz-Signature=") {
            signed.push(pair);
        }
        if pair.is_empty() {
            continue;
        }
        let (key, value) = pair.split_once('=').unwrap_or((pair, ""));
        if values.insert(decoded(key)?, decoded(value)?).is_some() {
            return None;
        }
    }
    let get = |key: &str| values.get(key).map_or("", String::as_str);
    let time = get("X-Amz-Date");
    let scope = get("X-Amz-Credential").split('/').collect::<Vec<_>>();
    let seconds = get("X-Amz-Expires");
    if get("Action") != "connect"
        || get("User") != name
        || get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256"
        || get("X-Amz-SignedHeaders") != "host"
        || scope
            != [
                scope[0],
                time.get(..8)?,
                &row.region,
                &row.service,
                "aws4_request",
            ]
        || !seconds.bytes().all(|b| b.is_ascii_digit())
    {
        return None;
    }
    signed.sort_unstable();
    verify(Signature {
        access_key_id: scope[0],
        session_token: get("X-Amz-Security-Token"),
        region: &row.region,
        service: &row.service,
        time,
        lifetime: Duration::from_secs(seconds.parse::<u16>().ok()?.into()),
        method: "GET",
        path: "/",
        query: &signed.join("&"),
        host: &host.to_ascii_lowercase(),
        body: &[],
        signature: get("X-Amz-Signature"),
    })
}
