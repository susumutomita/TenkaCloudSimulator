//! The paths on which the simulator serves content of an exercise under its
//! own origin: an App Engine application, or an object behind Media CDN.
use http::{HeaderMap, HeaderValue, Request};
use std::net::{IpAddr, SocketAddr};

/// Served HTML stays in an opaque sandbox without scripts: it never runs code
/// with the authority of the simulator origin.
pub const SECURITY: &str = "default-src 'none'; img-src data:; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; sandbox";

/// Sets the headers that no served content may change.
pub fn protect(headers: &mut HeaderMap) {
    for (name, value) in [
        ("content-security-policy", SECURITY),
        ("x-content-type-options", "nosniff"),
        ("referrer-policy", "no-referrer"),
        ("cross-origin-resource-policy", "same-origin"),
    ] {
        headers.insert(name, HeaderValue::from_static(value));
    }
}

/// The address of the client, None when the embedding server gave none.
pub fn client<B>(request: &Request<B>) -> Option<IpAddr> {
    let peer = request.extensions().get::<SocketAddr>()?;
    Some(peer.ip().to_canonical())
}

/// The request headers that the client meant for the served content: without
/// those of the simulator, its credentials and those of the connection.
pub fn headers(given: &HeaderMap) -> Vec<(&str, Vec<u8>)> {
    let mut out = Vec::new();
    for (name, value) in given {
        let name = name.as_str();
        let hidden = ["x-simulator-", "x-tenkacloud-", "proxy-"]
            .iter()
            .any(|prefix| name.starts_with(prefix))
            || matches!(
                name,
                "host"
                    | "cookie"
                    | "connection"
                    | "keep-alive"
                    | "te"
                    | "trailer"
                    | "transfer-encoding"
                    | "upgrade"
                    | "content-length"
                    | "x-amz-security-token"
            )
            || name == "authorization"
                && given.get(name).is_some_and(|first| {
                    String::from_utf8_lossy(first.as_bytes()).contains("Credential=TCSIM")
                });
        if !hidden {
            out.push((name, value.as_bytes().to_vec()));
        }
    }
    let kept: Vec<String> = cookies(given)
        .filter(|(name, _)| !name.starts_with("tcsim_"))
        .map(|(name, value)| format!("{name}={value}"))
        .collect();
    if !kept.is_empty() {
        out.push(("cookie", kept.join("; ").into_bytes()));
    }
    out
}

/// The cookies with a correct name and value, without the quotes of a value.
pub fn cookies(headers: &HeaderMap) -> impl Iterator<Item = (&str, &str)> {
    headers
        .get_all("cookie")
        .iter()
        .flat_map(|line| line.as_bytes().split(|b| *b == b';'))
        .filter_map(|part| {
            let part = std::str::from_utf8(part).ok()?.trim_ascii();
            let (name, value) = part.split_once('=').unwrap_or((part, ""));
            let name = name.trim_ascii();
            let value = value
                .strip_prefix('"')
                .and_then(|v| v.strip_suffix('"'))
                .unwrap_or(value);
            let plain = |b: u8| (b' '..=b'~').contains(&b) && !matches!(b, b'"' | b';' | b'\\');
            (is_name(name) && value.bytes().all(plain)).then_some((name, value))
        })
}

/// Whether a text can be the name of a header or a cookie.
pub fn is_name(name: &str) -> bool {
    !name.is_empty()
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"!#$%&'*+-.^_`|~".contains(&b))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn nothing_of_the_simulator_reaches_the_content() {
        let mut given = HeaderMap::new();
        for (name, value) in [
            ("host", "127.0.0.1"),
            ("x-trace", "1"),
            ("x-trace", "2"),
            ("x-simulator-token", "secret"),
            ("authorization", "AWS4 Credential=TCSIM/1"),
            ("cookie", "tcsim_abc=secret; app=\"1\"; b ad=1; bad=\\"),
            ("cookie", "two"),
            ("connection", "close"),
        ] {
            given.append(name, value.parse().unwrap());
        }
        let seen = headers(&given);
        let expected: &[(&str, Vec<u8>)] = &[
            ("x-trace", b"1".into()),
            ("x-trace", b"2".into()),
            ("cookie", b"app=1; two=".into()),
        ];
        assert_eq!(seen, expected);
    }
}
