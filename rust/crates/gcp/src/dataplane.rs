//! The rules of the paths on which the simulator serves content of an exercise
//! under its own origin, such as a deployed function.
use http::{HeaderMap, HeaderValue, Request, header};
use std::net::{IpAddr, SocketAddr};

/// Keeps served HTML in an opaque, script-free sandbox: it never runs code with
/// the authority of the simulator origin.
const SECURITY: &str = "default-src 'none'; img-src data:; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; sandbox";

/// Sets the headers that no served content may change.
pub fn protect(headers: &mut HeaderMap) {
    for (name, value) in [
        (header::CONTENT_SECURITY_POLICY, SECURITY),
        (header::X_CONTENT_TYPE_OPTIONS, "nosniff"),
        (header::REFERRER_POLICY, "no-referrer"),
        (
            header::HeaderName::from_static("cross-origin-resource-policy"),
            "same-origin",
        ),
    ] {
        headers.insert(name, HeaderValue::from_static(value));
    }
}

/// The request headers that the client meant for the served content, with their
/// names as HTTP/1.1 writes them. Those of the simulator, its credentials and
/// those of the connection are left out.
pub fn headers<T>(request: &Request<T>) -> Vec<(String, Vec<u8>)> {
    let mut out = Vec::new();
    for (name, value) in request.headers() {
        let name = name.as_str();
        let left_out = ["x-simulator-", "x-tenkacloud-", "proxy-"]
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
            );
        if !left_out && !(name == "authorization" && is_ours(request.headers())) {
            out.push((written(name), value.as_bytes().to_vec()));
        }
    }
    let kept: Vec<String> = request
        .headers()
        .get_all(header::COOKIE)
        .iter()
        .flat_map(|line| line.as_bytes().split(|b| *b == b';'))
        .filter_map(cookie)
        .filter(|(name, _)| !name.starts_with("tcsim_"))
        .map(|(name, value)| format!("{name}={value}"))
        .collect();
    if !kept.is_empty() {
        out.push(("Cookie".into(), kept.join("; ").into_bytes()));
    }
    out
}

/// Whether the request is signed with a key of the simulator.
fn is_ours(headers: &HeaderMap) -> bool {
    headers.get(header::AUTHORIZATION).is_some_and(|value| {
        value
            .as_bytes()
            .windows(16)
            .any(|part| part == b"Credential=TCSIM")
    })
}

/// A header name with a capital letter at the start of each word.
fn written(name: &str) -> String {
    let mut start = true;
    name.chars()
        .map(|c| {
            let c = if start { c.to_ascii_uppercase() } else { c };
            start = c == '-';
            c
        })
        .collect()
}

/// A cookie with a name and a value that Cookie may hold. The value may be absent.
fn cookie(pair: &[u8]) -> Option<(&str, &str)> {
    let pair = std::str::from_utf8(pair).ok()?.trim();
    let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
    let name = name.trim();
    let quoted = value.strip_prefix('"').and_then(|v| v.strip_suffix('"'));
    let value = quoted.unwrap_or(value);
    let token = |b: u8| b.is_ascii_alphanumeric() || b"!#$%&'*+-.^_`|~".contains(&b);
    let plain = |b: u8| (0x20..0x7f).contains(&b) && !matches!(b, b'"' | b';' | b'\\');
    (!name.is_empty() && name.bytes().all(token) && value.bytes().all(plain))
        .then_some((name, value))
}

/// The address of the client, None when the transport does not give it.
pub fn client<T>(request: &Request<T>) -> Option<IpAddr> {
    let at = request.extensions().get::<SocketAddr>()?;
    Some(at.ip().to_canonical())
}

/// The bytes of a percent-encoded path, None when it is malformed.
pub fn unescape(path: &str) -> Option<Vec<u8>> {
    let complete = path.split('%').skip(1).all(|rest| {
        rest.as_bytes()
            .get(..2)
            .is_some_and(|digits| digits.iter().all(u8::is_ascii_hexdigit))
    });
    complete.then(|| percent_encoding::percent_decode_str(path).collect())
}

/// The path of a URL with only the escapes that it needs.
pub fn escape(path: &[u8]) -> String {
    const KEPT: &percent_encoding::AsciiSet = &percent_encoding::NON_ALPHANUMERIC
        .remove(b'-')
        .remove(b'_')
        .remove(b'.')
        .remove(b'~')
        .remove(b'$')
        .remove(b'&')
        .remove(b'+')
        .remove(b',')
        .remove(b'/')
        .remove(b':')
        .remove(b';')
        .remove(b'=')
        .remove(b'@');
    percent_encoding::percent_encode(path, KEPT).to_string()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_headers_for_the_content_pass() {
        let request = Request::builder()
            .header("host", "127.0.0.1:9000")
            .header("x-simulator-token", "secret")
            .header("x-tenkacloud-a", "b")
            .header("connection", "close")
            .header("authorization", "AWS4-HMAC-SHA256 Credential=TCSIM1/x")
            .header(
                "cookie",
                "tcsim_session=secret; a=1; b=\"2\"; c=x\\; =4; d e=5; g",
            )
            .header("cookie", "f=6=7")
            .header("x-request-id", "42")
            .body(())
            .unwrap();
        let text = |bytes: Vec<u8>| String::from_utf8(bytes).unwrap();
        let all: Vec<(String, String)> = headers(&request)
            .into_iter()
            .map(|(name, value)| (name, text(value)))
            .collect();
        let pair = |a: &str, b: &str| (a.to_owned(), b.to_owned());
        assert_eq!(
            all,
            [
                pair("X-Request-Id", "42"),
                pair("Cookie", "a=1; b=2; g=; f=6=7")
            ]
        );
        assert_eq!(unescape("a%2Fb%FF"), Some(b"a/b\xff".to_vec()));
        assert_eq!(unescape("a%2"), None);
        assert_eq!(escape("/a b/é@;,?".as_bytes()), "/a%20b/%C3%A9@;,%3F");
    }
}
