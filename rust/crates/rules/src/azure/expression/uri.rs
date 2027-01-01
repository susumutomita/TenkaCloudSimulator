//! Absolute and relative URIs as the function `uri` joins them (RFC 3986,
//! section 5.2). Parts that were written with escapes keep them.
use alloc::{
    string::{String, ToString},
    vec::Vec,
};
use core::{fmt::Write, net::Ipv6Addr};

/// The punctuation that stays as it is in each part. Letters and digits
/// always do.
const PATH: &str = "-._~$&+,/:;=@";
const HOST: &str = "-._~!\"$&'()*+,:;<=>[]";
const USER: &str = "-._~$&+,;=";
const FRAGMENT: &str = "-._~!$&()*+,/:;=?@";
const PLAIN: &str = "-._~";

fn keeps(part: &str, byte: u8) -> bool {
    byte.is_ascii_alphanumeric() || part.as_bytes().contains(&byte)
}

fn escaped(bytes: &[u8], part: &str) -> String {
    let mut out = String::with_capacity(bytes.len());
    for &byte in bytes {
        if keeps(part, byte) {
            out.push(char::from(byte));
        } else {
            let _ = write!(out, "%{byte:02X}");
        }
    }
    out
}

/// A text for one component of a URI.
pub fn component(text: &str) -> String {
    escaped(text.as_bytes(), PLAIN)
}

/// The bytes that an escaped text stands for.
fn bytes(text: &str) -> Option<Vec<u8>> {
    let mut out = Vec::with_capacity(text.len());
    let mut rest = text.as_bytes();
    while let [first, tail @ ..] = rest {
        rest = tail;
        if *first != b'%' {
            out.push(*first);
            continue;
        }
        let digit = |at: usize| char::from(*rest.get(at)?).to_digit(16);
        out.push((digit(0)? * 16 + digit(1)?) as u8);
        rest = &rest[2..];
    }
    Some(out)
}

pub fn unescaped(text: &str) -> Option<String> {
    String::from_utf8(bytes(text)?).ok()
}

/// A path or a fragment: what it means, and how it was written if that is
/// not the usual way.
#[derive(Clone, Default)]
struct Part {
    bytes: Vec<u8>,
    written: Option<String>,
}

impl Part {
    fn read(text: &str, kept: &str) -> Option<Self> {
        let bytes = bytes(text)?;
        let written = (escaped(&bytes, kept) != text).then(|| text.to_string());
        Some(Self { bytes, written })
    }

    fn show(&self, kept: &str) -> String {
        match &self.written {
            Some(text)
                if text
                    .bytes()
                    .all(|b| keeps(kept, b) || b"!$&'()*+,;=:@[]%".contains(&b)) =>
            {
                text.clone()
            }
            _ if kept == PATH && self.bytes == b"*" => "*".into(),
            _ => escaped(&self.bytes, kept),
        }
    }
}

#[derive(Clone, Default)]
struct Uri {
    scheme: String,
    /// What follows a scheme without a slash.
    opaque: String,
    user: Option<String>,
    host: Vec<u8>,
    path: Part,
    /// None without a question mark.
    query: Option<String>,
    fragment: Part,
    /// A scheme and a path without `//` between them.
    bare: bool,
}

fn port(text: &str) -> bool {
    text.is_empty()
        || text
            .strip_prefix(':')
            .is_some_and(|digits| digits.bytes().all(|b| b.is_ascii_digit()))
}

/// Escapes in a host stand only for letters outside of ASCII, and for the
/// percent sign before the zone of an address.
fn host_bytes(text: &str) -> Option<Vec<u8>> {
    let out = bytes(text)?;
    let mut pieces = text.split('%');
    let first = pieces.next()?;
    let plain = |piece: &str| piece.bytes().all(|b| !b.is_ascii() || keeps(HOST, b));
    let fits = plain(first)
        && pieces.all(|piece| {
            (piece.as_bytes()[0] >= b'8' || piece.starts_with("25")) && plain(&piece[2..])
        });
    fits.then_some(out)
}

fn zone_bytes(text: &str) -> Option<Vec<u8>> {
    let out = bytes(text)?;
    let plain = |byte: u8| byte == b' ' || keeps(HOST, byte);
    let mut pieces = text.split('%');
    let first = pieces.next()?;
    let fits = first.bytes().all(|b| !b.is_ascii() || keeps(HOST, b))
        && pieces.all(|piece| {
            let value = bytes(&["%", &piece[..2]].concat()).unwrap_or_default();
            (piece.starts_with("25") || value.iter().all(|b| plain(*b)))
                && piece[2..].bytes().all(|b| !b.is_ascii() || keeps(HOST, b))
        });
    fits.then_some(out)
}

fn host(scheme: &str, text: &str) -> Option<Vec<u8>> {
    match text.rfind('[') {
        Some(0) => {
            let end = text.rfind(']')?;
            let (inside, after) = (&text[1..end], &text[end + 1..]);
            if !port(after) {
                return None;
            }
            let (address, zone) = match inside.find("%25") {
                Some(at) => (host_bytes(&inside[..at])?, zone_bytes(&inside[at..])?),
                None => (host_bytes(inside)?, Vec::new()),
            };
            core::str::from_utf8(&address)
                .ok()?
                .parse::<Ipv6Addr>()
                .ok()?;
            if zone.len() == 1 {
                return None;
            }
            Some([b"[", address.as_slice(), &zone, b"]", after.as_bytes()].concat())
        }
        Some(_) => None,
        None => {
            let strict = matches!(scheme, "http" | "https");
            let colon = if strict {
                text.find(':')
            } else {
                text.rfind(':')
            };
            if colon.is_some_and(|at| !port(&text[at..])) {
                return None;
            }
            host_bytes(text)
        }
    }
}

fn user(text: &str) -> Option<String> {
    if !text
        .bytes()
        .all(|b| b.is_ascii_alphanumeric() || b"-._:~!$&'()*+,;=%@".contains(&b))
    {
        return None;
    }
    let show = |part: &str| bytes(part).map(|b| escaped(&b, USER));
    Some(match text.split_once(':') {
        None => show(text)?,
        Some((name, word)) => [show(name)?, show(word)?].join(":"),
    })
}

/// The scheme and the rest. None if a colon has nothing before it.
fn scheme(text: &str) -> Option<(&str, &str)> {
    let end = text
        .bytes()
        .position(|b| !b.is_ascii_alphanumeric() && !b"+-.".contains(&b));
    match end {
        Some(0) if text.starts_with(':') => None,
        Some(at) if text[at..].starts_with(':') && text.as_bytes()[0].is_ascii_alphabetic() => {
            Some((&text[..at], &text[at + 1..]))
        }
        _ => Some(("", text)),
    }
}

impl Uri {
    fn parse(text: &str) -> Option<Self> {
        let (text, fragment) = text.split_once('#').unwrap_or((text, ""));
        if text.bytes().any(|b| b.is_ascii_control()) {
            return None;
        }
        let mut out = Self {
            fragment: Part::read(fragment, FRAGMENT)?,
            ..Self::default()
        };
        if text == "*" {
            out.path.bytes = b"*".to_vec();
            return Some(out);
        }
        let (scheme, mut rest) = scheme(text)?;
        out.scheme = scheme.to_ascii_lowercase();
        if let Some((before, query)) = rest.split_once('?') {
            rest = before;
            out.query = Some(query.into());
        }
        if !rest.starts_with('/') {
            if !out.scheme.is_empty() {
                out.opaque = rest.into();
                return Some(out);
            }
            if rest.split('/').next().is_some_and(|s| s.contains(':')) {
                return None;
            }
        }
        let authority = rest
            .strip_prefix("//")
            .filter(|_| !out.scheme.is_empty() || !rest.starts_with("///"));
        if let Some(authority) = authority {
            let (named, path) = authority.split_at(authority.find('/').unwrap_or(authority.len()));
            rest = path;
            let (who, at) = match named.rsplit_once('@') {
                Some((who, at)) => (Some(who), at),
                None => (None, named),
            };
            out.host = host(&out.scheme, at)?;
            out.user = match who {
                Some(who) => Some(user(who)?),
                None => None,
            };
        } else {
            out.bare = !out.scheme.is_empty() && rest.starts_with('/');
        }
        out.path = Part::read(rest, PATH)?;
        Some(out)
    }

    fn resolve(&self, mut to: Self) -> Option<Self> {
        let absolute = !to.scheme.is_empty() || !to.host.is_empty() || to.user.is_some();
        if to.scheme.is_empty() {
            to.scheme.clone_from(&self.scheme);
        }
        if absolute {
            to.path = Part::read(&walk(&to.path.show(PATH), ""), PATH)?;
            return Some(to);
        }
        let empty = to.path.bytes.is_empty();
        if empty && to.query.is_none() {
            // An empty query of the base is not inherited with its mark.
            to.query = self.query.clone().filter(|query| !query.is_empty());
            if to.fragment.bytes.is_empty() {
                to.fragment = self.fragment.clone();
            }
        }
        if empty && !self.opaque.is_empty() {
            to.opaque.clone_from(&self.opaque);
            return Some(to);
        }
        to.host.clone_from(&self.host);
        to.user.clone_from(&self.user);
        to.path = Part::read(&walk(&self.path.show(PATH), &to.path.show(PATH)), PATH)?;
        Some(to)
    }

    fn show(&self) -> String {
        let mut out = String::new();
        if !self.scheme.is_empty() {
            out.push_str(&self.scheme);
            out.push(':');
        }
        if self.opaque.is_empty() {
            let nobody = self.host.is_empty() && self.user.is_none();
            if !(self.scheme.is_empty() && nobody || self.bare && nobody) {
                if !nobody || !self.path.bytes.is_empty() {
                    out.push_str("//");
                }
                if let Some(user) = &self.user {
                    out.push_str(user);
                    out.push('@');
                }
                out.push_str(&escaped(&self.host, HOST));
            }
            let path = self.path.show(PATH);
            let mut path = path.as_str();
            if self.bare && nobody && path.starts_with("//") {
                out.push_str("%2F");
                path = &path[1..];
            }
            if !path.is_empty() && !path.starts_with('/') && !self.host.is_empty() {
                out.push('/');
            }
            if out.is_empty() && path.split('/').next().is_some_and(|s| s.contains(':')) {
                out.push_str("./");
            }
            out.push_str(path);
        } else {
            out.push_str(&self.opaque);
        }
        if let Some(query) = &self.query {
            out.push('?');
            out.push_str(query);
        }
        if !self.fragment.bytes.is_empty() {
            out.push('#');
            out.push_str(&self.fragment.show(FRAGMENT));
        }
        out
    }
}

/// The path of a reference below a base, without its dot segments.
fn walk(base: &str, to: &str) -> String {
    let full = match to.chars().next() {
        None => base.to_string(),
        Some('/') => to.to_string(),
        Some(_) => [&base[..base.rfind('/').map_or(0, |at| at + 1)], to].concat(),
    };
    if full.is_empty() {
        return full;
    }
    let mut out = String::from("/");
    let mut first = true;
    let mut last = "";
    for step in full.split('/') {
        last = step;
        match step {
            "." => first = false,
            ".." => {
                out.truncate(out[1..].rfind('/').map_or(1, |at| at + 1));
                first = out.len() == 1;
            }
            _ => {
                if !first {
                    out.push('/');
                }
                out.push_str(step);
                first = false;
            }
        }
    }
    if matches!(last, "." | "..") {
        out.push('/');
    }
    if out[1..].starts_with('/') {
        out.remove(0);
    }
    out
}

/// The address of `to`, seen from `base`.
pub fn joined(base: &str, to: &str) -> Result<String, &'static str> {
    let from = Uri::parse(base)
        .filter(|uri| !uri.scheme.is_empty())
        .ok_or("the base URI is not absolute.")?;
    let to = if base.ends_with('/') {
        to.strip_prefix('/').unwrap_or(to)
    } else {
        to
    };
    Uri::parse(to)
        .and_then(|to| from.resolve(to))
        .map(|uri| uri.show())
        .ok_or("the relative URI is not valid.")
}

#[test]
fn references_resolve_as_in_rfc_3986() {
    for (base, to, want) in [
        ("http://a/b/c/d;p?q", "g?y#s", "http://a/b/c/g?y#s"),
        ("http://a/b/c/d;p?q", "../../../g", "http://a/g"),
        ("http://a/b/c/d;p?q", "", "http://a/b/c/d;p?q"),
        ("http://a/b/c/d;p?q", "//u:p@h:1/./x", "http://u:p@h:1/x"),
        (
            "https://example.test/a/",
            "/b c",
            "https://example.test/a/b%20c",
        ),
        (
            "https://example.test/a%2Fb",
            "c%2fd",
            "https://example.test/c%2fd",
        ),
        (
            "https://[fe80::1%25en0]:8/a",
            "é",
            "https://[fe80::1%25en0]:8/%C3%A9",
        ),
        ("mailto:a@b", "", "mailto:a@b"),
        ("mailto:a@b", "c", "mailto:///c"),
    ] {
        assert_eq!(joined(base, to).as_deref(), Ok(want), "{base} {to}");
    }
    for (base, to) in [
        ("a/b", "c"),
        (":x", "c"),
        ("http://a b/", "c"),
        ("http://a:b/", "c"),
        ("http://[::1/", "c"),
        ("http://a/", "%zz"),
        ("http://a/", "x:y/\u{7f}"),
    ] {
        assert!(joined(base, to).is_err(), "{base} {to}");
    }
    assert_eq!(component("a b/é~"), "a%20b%2F%C3%A9~");
    assert_eq!(unescaped("a%20b+").as_deref(), Some("a b+"));
    assert!(unescaped("%ff").is_none() && unescaped("%2").is_none());
}
