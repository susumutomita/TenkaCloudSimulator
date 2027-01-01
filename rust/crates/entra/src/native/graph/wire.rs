//! Reads a request as the listener received it.
use super::super::{Arrival, Request};
use super::answer::{INVALID, Refusal};
use http::{HeaderMap, Method, header};
use regex::bytes::Regex;
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::LazyLock,
};

const MAX_BODY: usize = 16 << 10;
const MAX_QUERY: usize = 2048;
const MAX_PARAMETERS: usize = 10_000;

/// A request whose form is valid for every operation.
pub(super) struct Call<'a> {
    pub method: &'a Method,
    /// Without escapes.
    pub path: String,
    pub query: &'a str,
    /// The declared media type in lower case, or nothing.
    pub media: String,
    pub headers: &'a HeaderMap,
    pub authorization: &'a [u8],
    pub body: &'a str,
}

impl<'a> Call<'a> {
    pub fn read(request: &'a Request) -> Result<Self, Refusal> {
        let headers = request.headers();
        let (uri, method) = (request.uri(), request.method());
        let mut authorization = headers.get_all(header::AUTHORIZATION).iter();
        let first = authorization.next();
        let relative = request
            .extensions()
            .get::<Arrival>()
            .is_some_and(|arrival| !arrival.absolute);
        if !relative
            || uri.query().is_some_and(str::is_empty)
            || uri.query().is_some_and(|query| query.len() > MAX_QUERY)
            || authorization.next().is_some()
        {
            return Err(INVALID);
        }
        let path = plain_path(uri.path(), method == Method::GET).ok_or(INVALID)?;
        if request.body().len() > MAX_BODY {
            return Err(Refusal::TooLong);
        }
        let types: Vec<_> = headers
            .get_all(header::CONTENT_TYPE)
            .iter()
            .map(|value| value.as_bytes())
            .collect();
        Ok(Self {
            path,
            body: std::str::from_utf8(request.body()).map_err(|_| INVALID)?,
            query: uri.query().unwrap_or_default(),
            media: declared_media(&types),
            authorization: first.map(|value| value.as_bytes()).unwrap_or_default(),
            method,
            headers,
        })
    }

    pub fn is(&self, method: &Method) -> bool {
        self.method == method
    }
    /// A request with this media type and without a query.
    pub fn plain(&self, media: &str) -> bool {
        self.query.is_empty() && self.media == media
    }
}

pub(super) const JSON: &str = "application/json";
pub(super) const FORM: &str = "application/x-www-form-urlencoded";

/// Refuses escapes in a path that could have another meaning. Characters that
/// every client has to escape are permitted, and so is a client that sends the
/// @ of a user principal name as %40.
fn plain_path(raw: &str, read: bool) -> Option<String> {
    let path = unescape(raw.as_bytes(), false)?;
    let plain = raw.as_bytes() == path
        || raw == escape_path(&path)
        || read && raw.starts_with("/v1.0/users/") && raw.replace("%40", "@").as_bytes() == path;
    plain.then(|| String::from_utf8_lossy(&path).into_owned())
}

/// The escapes that a path needs, and no other.
fn escape_path(path: &[u8]) -> String {
    let mut text = String::with_capacity(path.len());
    for &byte in path {
        if byte.is_ascii_alphanumeric() || b"-_.~$&+,/:;=@".contains(&byte) {
            text.push(byte.into());
        } else {
            text.push_str(&format!("%{byte:02X}"));
        }
    }
    text
}

fn unescape(text: &[u8], plus: bool) -> Option<Vec<u8>> {
    let mut result = Vec::with_capacity(text.len());
    let mut rest = text.iter();
    while let Some(&byte) = rest.next() {
        result.push(match byte {
            b'%' => {
                let mut digit = || char::from(*rest.next()?).to_digit(16);
                u8::try_from(digit()? << 4 | digit()?).ok()?
            }
            b'+' if plus => b' ',
            _ => byte,
        });
    }
    Some(result)
}

/// The parameters of a query or a form. No operation permits a repeated one. A
/// value can have bytes that are not UTF-8.
pub(super) type Query = BTreeMap<String, Vec<u8>>;

pub(super) fn parameters(text: &str) -> Option<Query> {
    if text.bytes().filter(|b| *b == b'&').count() >= MAX_PARAMETERS {
        return None;
    }
    let mut found = Query::new();
    for pair in text.split('&').filter(|pair| !pair.is_empty()) {
        if pair.contains(';') {
            return None;
        }
        let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
        let name = String::from_utf8_lossy(&unescape(name.as_bytes(), true)?).into_owned();
        let value = unescape(value.as_bytes(), true)?;
        if found.insert(name, value).is_some() {
            return None;
        }
    }
    Some(found)
}

// The form of a Content-Type header. No space is allowed around the "=" of a
// parameter, and a parameter can be missing between two semicolons.
// https://www.rfc-editor.org/rfc/rfc9110.html#section-5.6.6
const TOKEN: &str = "[-!#$%&'*+.^_`|~0-9A-Za-z]+";

fn parameter() -> String {
    format!(r#"[ \t]*;[ \t]*(?:({TOKEN})=(?:{TOKEN}|"(?:[^"\\]|\\.)*"))?"#)
}

/// The media type of a request that declares exactly one, in lower case, or
/// nothing. A parameter must not repeat (RFC 6838, 4.3).
fn declared_media(values: &[&[u8]]) -> String {
    static FORM: LazyLock<Regex> = LazyLock::new(|| {
        let parameter = parameter();
        Regex::new(&format!("(?-u)^({TOKEN}/{TOKEN})((?:{parameter})*)$")).expect("valid pattern")
    });
    static PARAMETER: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(&format!("(?-u){}", parameter())).expect("valid pattern"));
    let [value] = values else {
        return String::new();
    };
    let Some(declared) = FORM.captures(value) else {
        return String::new();
    };
    let mut seen = BTreeSet::new();
    for parameter in PARAMETER.captures_iter(&declared[2]) {
        if let Some(name) = parameter.get(1)
            && !seen.insert(name.as_bytes().to_ascii_lowercase())
        {
            return String::new();
        }
    }
    String::from_utf8_lossy(&declared[1]).to_ascii_lowercase()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_harmless_escapes_are_permitted_in_a_path() {
        for (raw, path) in [
            ("/v1.0/a(appId='x')", "/v1.0/a(appId='x')"),
            ("/v1.0/a%28appId=%27x%27%29", "/v1.0/a(appId='x')"),
            ("/v1.0/users/a%40b", "/v1.0/users/a@b"),
            ("/v1.0/%E6%BD%AE", "/v1.0/潮"),
        ] {
            assert_eq!(plain_path(raw, true).as_deref(), Some(path));
        }
        for raw in ["/v1.0/a%2Fb", "/v1.0/%61", "/v1.0/a%40b", "/a%zz", "/a%4"] {
            assert_eq!(plain_path(raw, true), None, "{raw}");
        }
        assert_eq!(plain_path("/v1.0/users/a%40b", false), None);
    }

    #[test]
    fn a_body_has_one_declared_type() {
        for valid in [
            "application/JSON",
            "application/json;",
            "application/json; ;charset=\"a;b=\\\"c\"",
            "application/json ;\tcharset=utf-8",
        ] {
            assert_eq!(declared_media(&[valid.as_bytes()]), JSON, "{valid}");
        }
        for refused in [
            "application/json; charset",
            "application/json; charset= utf-8",
            "application/json; a=1; A=1",
            "application/json, text/plain",
            "json",
        ] {
            assert_eq!(declared_media(&[refused.as_bytes()]), "", "{refused}");
        }
        assert_eq!(declared_media(&[JSON.as_bytes(), JSON.as_bytes()]), "");
    }

    #[test]
    fn parameters_do_not_repeat() {
        let found = parameters("&$select=a+b%2c&x=%ff").unwrap();
        assert_eq!(found["$select"], b"a b,");
        assert_eq!(found["x"], b"\xff");
        for refused in ["a=1&a=1", "a;b", "a=%zz", "a=%4"] {
            assert!(parameters(refused).is_none(), "{refused}");
        }
    }
}
