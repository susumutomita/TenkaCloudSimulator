//! Session Manager data-channel wire forms. Recognition alone never grants
//! access. Signature verification and a bound, single-use opening are separate.
use http::{Method, Request};
use percent_encoding::percent_decode_str;
use serde::de::{self, MapAccess, Visitor};
use std::fmt::{self, Write};

pub const PATH: &str = "/v1/data-channel/";
pub const QUERY: &str = "role=publish_subscribe";
pub const SERVICE: &str = "ssmmessages";

fn escape(value: &str, allowed: &[u8]) -> String {
    let mut out = String::with_capacity(value.len());
    for b in value.bytes() {
        if b.is_ascii_alphanumeric() || b"-._~".contains(&b) || allowed.contains(&b) {
            out.push(char::from(b))
        } else {
            write!(out, "%{b:02X}").expect("string write");
        }
    }
    out
}

/// Match net/url.URL.String for a decoded path and the request's host.
/// The caller supplies TLS from the connection, never a forwarded header.
pub fn url(host: &str, tls: bool, id: &str) -> String {
    let scheme = if tls { "wss" } else { "ws" };
    let authority = escape(host, b"!$&'()*+,;=:[]<>\"");
    let id = escape(id, b"$&+,/:;=@");
    format!("{scheme}://{authority}{PATH}{id}?{QUERY}")
}

/// The signature layer supplies the already escaped URI path. A literal
/// percent sign is escaped again, preserving the original spelling of escapes.
pub fn signed_twice(escaped_path: &str) -> String {
    escape(escaped_path, b"/")
}

pub fn request<B>(req: &Request<B>) -> bool {
    if req.method() != Method::GET
        || req.uri().query() != Some(QUERY)
        || req
            .headers()
            .get("x-amz-target")
            .is_some_and(|v| !v.is_empty())
    {
        return false;
    }
    // Go's net/url parser rejects malformed percent escapes before routing.
    // Bound allocation before decoding a fully escaped prefix and ID.
    let path = req.uri().path();
    if path.len() > 3 * (PATH.len() + 96)
        || path
            .split('%')
            .skip(1)
            .any(|s| s.len() < 2 || !s.as_bytes()[..2].iter().all(u8::is_ascii_hexdigit))
    {
        return false;
    }
    let decoded: Vec<u8> = percent_decode_str(path).collect();
    decoded
        .strip_prefix(PATH.as_bytes())
        .is_some_and(|id| !id.is_empty() && id.len() <= 96 && !id.contains(&b'/'))
}

struct Opening;
impl<'de> Visitor<'de> for Opening {
    type Value = String;
    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("a data-channel opening")
    }
    fn visit_map<M: MapAccess<'de>>(self, mut fields: M) -> Result<String, M::Error> {
        let mut version = String::new();
        let mut value = String::new();
        while let Some(key) = fields.next_key::<String>()? {
            // Go's case-insensitive JSON field match also folds long s and
            // Kelvin sign onto ASCII. Null leaves an existing string unchanged.
            let name = key.replace('ſ', "s").replace('K', "k").to_ascii_lowercase();
            let field = fields.next_value::<Option<String>>()?;
            match name.as_str() {
                "messageschemaversion" => {
                    if let Some(s) = field {
                        version = s
                    }
                }
                "tokenvalue" => {
                    if let Some(s) = field {
                        value = s
                    }
                }
                "requestid" | "clientid" | "clientversion" => (),
                _ => return Err(de::Error::custom("invalid data-channel field")),
            }
        }
        if version != "1.0" {
            return Err(de::Error::custom("invalid data-channel version"));
        }
        Ok(value)
    }
}

/// Parse the bounded JSON envelope only. As in the Go decoder, a missing
/// string has its zero value. The caller must validate the opening separately.
pub fn decode(raw: &[u8]) -> Option<String> {
    let document = tenka_sim_wire::local::terminal_document(raw)?;
    let mut d = serde_json::Deserializer::from_slice(&document);
    de::Deserializer::deserialize_map(&mut d, Opening).ok()
}
#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn stream_url_uses_the_incoming_authority_and_transport() {
        assert_eq!(
            url("localhost:4566", false, "test:unit+1"),
            "ws://localhost:4566/v1/data-channel/test:unit+1?role=publish_subscribe"
        );
        assert_eq!(
            url("[::1]:9443", true, "a b?#%あ"),
            "wss://[::1]:9443/v1/data-channel/a%20b%3F%23%25%E3%81%82?role=publish_subscribe"
        );
        assert_eq!(
            url("[fe80::1%local]", false, "!()'$&+,/:;=@"),
            "ws://[fe80::1%25local]/v1/data-channel/%21%28%29%27$&+,/:;=@?role=publish_subscribe"
        );
    }

    #[test]
    fn signing_path_preserves_slashes_and_escapes_each_byte_again() {
        assert_eq!(
            signed_twice("/v1/data-channel/a%20b:+~_-."),
            "/v1/data-channel/a%2520b%3A%2B~_-."
        );
        assert_eq!(signed_twice("//a b/あ//"), "//a%20b/%E3%81%82//");
    }

    #[test]
    fn exact_decoded_path_and_unmodified_query_required() {
        let get = |id: &str| {
            Request::get(format!("{PATH}{id}?{QUERY}"))
                .body(())
                .unwrap()
        };
        assert!(request(&get("test")));
        assert!(request(&get(&"%61".repeat(96))));
        assert!(!request(&get(&"%61".repeat(97))));
        for id in ["", "x/y", "x%2Fy", "%2f", "%", "%0x"] {
            assert!(!request(&get(id)))
        }
        let mut req = get("test");
        req.headers_mut()
            .insert("x-amz-target", "other".parse().unwrap());
        assert!(!request(&req));
        req.headers_mut().remove("x-amz-target");
        *req.method_mut() = Method::POST;
        assert!(!request(&req));
        for query in ["", "role=publish_subscribe&", "role=publish%5Fsubscribe"] {
            assert!(!request(
                &Request::get(format!("{PATH}test?{query}"))
                    .body(())
                    .unwrap()
            ));
        }
    }

    #[test]
    fn only_the_expected_opening_document_is_accepted() {
        let fixture=br#"{"MessageSchemaVersion":"1.0","TokenValue":"inert","RequestId":"r","ClientId":"c","ClientVersion":"v"}"#;
        assert_eq!(decode(fixture).as_deref(), Some("inert"));
        assert_eq!(
            decode(br#"{"messageschemaversion":"1.0","TokenValue":null}"#).as_deref(),
            Some("")
        );
        assert_eq!(
            decode(br#"{"MessageSchemaVersion":"1.0","TokenValue":"\ud800"}"#).as_deref(),
            Some("\u{fffd}")
        );
        for raw in [
            r#"{}"#,
            r#"{"MessageSchemaVersion":"2.0"}"#,
            r#"{"MessageSchemaVersion":"1.0","Other":"x"}"#,
            r#"{"MessageSchemaVersion":"1.0","ClientId":true}"#,
            r#"{"MessageSchemaVersion":"1.0","TokenValue":"x","tokenvalue":"x"}"#,
            r#"{"MessageSchemaVersion":"1.0","TokenValue":"x","TokenValu\u0065":null}"#,
            r#"{"MessageSchemaVersion":"1.0"}[]"#,
        ] {
            assert!(decode(raw.as_bytes()).is_none())
        }
        let mut buf = fixture.to_vec();
        buf.resize(12000, b' ');
        assert!(decode(&buf).is_some());
        buf.push(b' ');
        assert!(decode(&buf).is_none());
        assert!(decode(b"{\"MessageSchemaVersion\":\"1.0\",\"TokenValue\":\"\xff\"}").is_none());
    }
}
