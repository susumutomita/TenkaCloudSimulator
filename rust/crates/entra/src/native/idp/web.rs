//! What reaches the listener and what leaves it.
use super::address::plain_path;
use crate::{Arrival, Reply, Request};
use http::{
    HeaderMap, StatusCode,
    header::{
        CONNECTION, CONTENT_LENGTH, CONTENT_TYPE, COOKIE, HOST, HeaderName, HeaderValue, ORIGIN,
        SET_COOKIE, TRANSFER_ENCODING,
    },
};
use percent_encoding::percent_decode;
use std::net::{IpAddr, Ipv4Addr};

pub const LONGEST_QUERY: usize = 8 << 10;
const LONGEST_FORM: usize = 1024;
const MOST_COOKIES: usize = 3000;

/// Accepts a request that this computer sent to the listener itself. Returns
/// the decoded path.
pub fn admitted(origin: &str, request: &Request) -> Option<Vec<u8>> {
    let arrival = request.extensions().get::<Arrival>()?;
    let headers = request.headers();
    let mut hosts = headers.get_all(HOST).iter().map(HeaderValue::as_bytes);
    let host = match request.uri().authority() {
        Some(authority) => authority.as_str().as_bytes(),
        None => hosts.next()?,
    };
    let mut origins = headers.get_all(ORIGIN).iter();
    let from = origins.next().map_or(&b""[..], HeaderValue::as_bytes);
    let forwarded = |name: &HeaderName| {
        matches!(name.as_str(), "authorization" | "forwarded")
            || name.as_str().starts_with("x-forwarded-")
    };
    (arrival.tls
        && !arrival.absolute
        && origin.strip_prefix("https://").map(str::as_bytes) == Some(host)
        && request.uri().query() != Some("")
        && arrival.peer.ip() == IpAddr::V4(Ipv4Addr::LOCALHOST)
        && arrival.peer.port() != 0
        && origins.next().is_none()
        && hosts.all(|other| other == host)
        && (from.is_empty() || from == origin.as_bytes())
        && !headers.keys().any(forwarded))
    .then(|| plain_path(request.uri().path()))?
}

/// Tells whether a request came without content.
pub fn without_content(request: &Request) -> bool {
    let headers = request.headers();
    request.body().is_empty()
        && !headers.contains_key(TRANSFER_ENCODING)
        && headers
            .get(CONTENT_LENGTH)
            .is_none_or(|length| length == "0")
}

pub type Pairs = Vec<(Vec<u8>, Vec<u8>)>;

/// Splits a query or a form into names and values. One wrong escape or one
/// semicolon makes all of it unusable.
pub fn pairs(text: &[u8]) -> Option<Pairs> {
    let mut found = Pairs::new();
    for pair in text.split(|b| *b == b'&') {
        if pair.contains(&b';') {
            return None;
        }
        if pair.is_empty() {
            continue;
        }
        let equals = pair.iter().position(|b| *b == b'=');
        let (name, value) = match equals {
            Some(at) => (&pair[..at], &pair[at + 1..]),
            None => (pair, &b""[..]),
        };
        found.push((unescape(name)?, unescape(value)?));
    }
    Some(found)
}

pub fn unescape(text: &[u8]) -> Option<Vec<u8>> {
    let whole = text
        .split(|b| *b == b'%')
        .skip(1)
        .all(|part| part.len() >= 2 && part[..2].iter().all(u8::is_ascii_hexdigit));
    let spaced: Vec<u8> = text
        .iter()
        .map(|b| if *b == b'+' { b' ' } else { *b })
        .collect();
    whole.then(|| percent_decode(&spaced).collect())
}

/// The value of a name that occurs once.
pub fn single<'a>(pairs: &'a Pairs, name: &str) -> Option<&'a [u8]> {
    let mut values = pairs.iter().filter(|(n, _)| n == name.as_bytes());
    let (_, value) = values.next()?;
    values.next().is_none().then_some(value)
}

/// What a form of this origin submitted: its flow and one of the fields that
/// it may have.
pub struct Form {
    pub flow: String,
    pub field: &'static str,
    pub value: Vec<u8>,
}

pub fn form(request: &Request, origin: &str, fields: &[&'static str]) -> Result<Form, Answer> {
    let mut kinds = request.headers().get_all(CONTENT_TYPE).iter();
    let kind = kinds
        .next()
        .map(|kind| String::from_utf8_lossy(kind.as_bytes()));
    let refused = Answer::refused(StatusCode::BAD_REQUEST);
    if !kind.is_some_and(|kind| urlencoded(&kind))
        || kinds.next().is_some()
        || request.headers().get(ORIGIN).is_none_or(|o| o != origin)
        || request.uri().query().is_some()
    {
        return Err(refused);
    }
    if request.body().len() > LONGEST_FORM {
        // The rest is not read, so that the connection has no next request.
        return Err(Answer {
            close: true,
            ..refused
        });
    }
    submitted(request.body(), fields).ok_or(refused)
}

fn submitted(body: &[u8], fields: &[&'static str]) -> Option<Form> {
    let pairs = pairs(body)?;
    let flow = single(&pairs, "flow")?;
    let (first, _) = pairs.iter().find(|(name, _)| name != b"flow")?;
    if pairs
        .iter()
        .any(|(name, _)| name != b"flow" && name != first)
    {
        return None;
    }
    fields.iter().find_map(|field| {
        Some(Form {
            flow: String::from_utf8_lossy(flow).into(),
            field,
            value: single(&pairs, field)?.to_vec(),
        })
    })
}

/// Reads a whole media type with its parameters. A wrong parameter makes all
/// of it wrong.
fn urlencoded(header: &str) -> bool {
    let (kind, mut rest) = header.split_at(header.find(';').unwrap_or(header.len()));
    let mut seen: Vec<(String, String)> = Vec::new();
    loop {
        rest = rest.trim_start();
        if rest.is_empty() || rest.trim() == ";" {
            return kind
                .trim()
                .eq_ignore_ascii_case("application/x-www-form-urlencoded");
        }
        let Some((name, value, next)) = parameter(rest) else {
            return false;
        };
        if seen.iter().any(|(n, v)| *n == name && *v != value) {
            return false;
        }
        seen.push((name, value));
        rest = next;
    }
}

fn token(text: &str) -> (&str, &str) {
    let special = |c: char| !c.is_ascii_graphic() || "()<>@,;:\\\"/[]?=".contains(c);
    text.split_at(text.find(special).unwrap_or(text.len()))
}

fn parameter(text: &str) -> Option<(String, String, &str)> {
    let (name, rest) = token(text.strip_prefix(';')?.trim_start());
    let rest = rest.trim_start().strip_prefix('=')?.trim_start();
    if name.is_empty() {
        return None;
    }
    let name = name.to_ascii_lowercase();
    let Some(quoted) = rest.strip_prefix('"') else {
        let (value, rest) = token(rest);
        return (!value.is_empty()).then(|| (name, value.into(), rest));
    };
    let mut value = String::new();
    let mut letters = quoted.char_indices().peekable();
    while let Some((at, letter)) = letters.next() {
        match letter {
            '"' => return Some((name, value, &quoted[at + 1..])),
            // Only a special character can be escaped.
            '\\' if letters
                .peek()
                .is_some_and(|(_, c)| "()<>@,;:\\\"/[]?=".contains(*c)) =>
            {
                value.extend(letters.next().map(|(_, c)| c));
            }
            _ => value.push(letter),
        }
    }
    None
}

/// The readable cookies of a request in their order.
pub fn cookies(headers: &HeaderMap) -> Vec<(String, String)> {
    let lines: Vec<&[u8]> = headers
        .get_all(COOKIE)
        .iter()
        .map(|v| v.as_bytes())
        .collect();
    let count: usize = lines.iter().map(|l| l.split(|b| *b == b';').count()).sum();
    if count > MOST_COOKIES {
        return Vec::new();
    }
    let parts = lines.iter().flat_map(|line| line.split(|b| *b == b';'));
    parts
        .filter_map(|part| {
            // No readable cookie has a character outside of ASCII.
            let part = std::str::from_utf8(part).ok()?.trim_matches([' ', '\t']);
            let (name, value) = part.split_once('=').unwrap_or((part, ""));
            let name = name.trim_matches([' ', '\t']);
            let quoted = value.strip_prefix('"').and_then(|v| v.strip_suffix('"'));
            let value = quoted.unwrap_or(value);
            let readable = |b: u8| matches!(b, b' '..=b'~') && !b"\";\\".contains(&b);
            (!name.is_empty() && token(name).1.is_empty() && value.bytes().all(readable))
                .then(|| (name.into(), value.into()))
        })
        .collect()
}

/// A cookie for this origin alone. Without an age it is removed.
pub fn cookie(name: &str, value: &str, age: Option<u64>) -> String {
    let age = age.unwrap_or_default();
    format!("{name}={value}; Path=/; Max-Age={age}; HttpOnly; Secure; SameSite=Strict")
}

/// An answer. All of them forbid a browser to store, frame or reinterpret it.
pub struct Answer {
    pub status: StatusCode,
    pub kind: &'static str,
    /// Where a form of this page can go.
    pub action: String,
    /// Tells the next page the origin of this one.
    pub named: bool,
    /// More of the content security policy, for what the page itself holds.
    pub policy: String,
    pub cookies: Vec<String>,
    pub close: bool,
    pub body: Vec<u8>,
}

impl Answer {
    pub fn new(kind: &'static str, body: Vec<u8>) -> Self {
        Self {
            status: StatusCode::OK,
            kind,
            action: "'none'".into(),
            named: false,
            policy: String::new(),
            cookies: Vec::new(),
            close: false,
            body,
        }
    }

    pub fn page(body: String) -> Self {
        Self::new("text/html; charset=utf-8", body.into_bytes())
    }

    /// Lets a form of this page go to one origin. A browser names the origin of
    /// a form only if the page permits it, and the receiver checks it.
    pub fn sends_to(&mut self, origin: &str) {
        self.action = origin.into();
        self.named = true;
    }

    pub fn text(status: StatusCode, text: &str) -> Self {
        let body = format!("{text}\n").into_bytes();
        Self {
            status,
            ..Self::new("text/plain; charset=utf-8", body)
        }
    }

    pub fn refused(status: StatusCode) -> Self {
        Self::text(status, "Local synthetic SAML request refused.")
    }

    pub fn reply(self) -> Reply {
        let policy = format!(
            "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action {}{}",
            self.action, self.policy
        );
        let referrer = if self.named { "origin" } else { "no-referrer" };
        let fixed = [
            ("cache-control", "no-store"),
            ("content-security-policy", policy.as_str()),
            ("content-type", self.kind),
            ("pragma", "no-cache"),
            ("referrer-policy", referrer),
            ("x-content-type-options", "nosniff"),
            ("x-frame-options", "DENY"),
        ];
        let fixed = fixed.map(|(name, value)| (HeaderName::from_static(name), value));
        let cookies = self.cookies.iter().map(|c| (SET_COOKIE, c.as_str()));
        let close = self.close.then_some((CONNECTION, "close"));
        let mut reply = Reply::new(self.body);
        *reply.status_mut() = self.status;
        for (name, value) in fixed.into_iter().chain(cookies).chain(close) {
            let Ok(value) = HeaderValue::from_str(value) else {
                return Self::refused(StatusCode::INTERNAL_SERVER_ERROR).reply();
            };
            reply.headers_mut().append(name, value);
        }
        reply
    }
}
