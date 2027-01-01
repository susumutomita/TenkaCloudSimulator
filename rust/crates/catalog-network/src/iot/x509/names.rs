//! The names that a certificate or its constraints can hold, as the reference
//! accepts them.
use std::net::{IpAddr, Ipv6Addr};

/// A domain has labels of visible characters. One of a constraint can start
/// with a dot, and no domain at all is one too.
pub(super) fn domain(text: &[u8], constraint: bool) -> bool {
    let named = match text {
        [] => return true,
        [b'.', rest @ ..] if constraint => rest,
        text => text,
    };
    labels(named)
}

fn labels(text: &[u8]) -> bool {
    text.split(|b| *b == b'.')
        .all(|label| !label.is_empty() && label.iter().all(u8::is_ascii_graphic))
}

pub(super) fn address(text: &str) -> bool {
    text.parse::<IpAddr>().is_ok()
}

/// A mailbox: a quoted text or an atom with dots, and a domain.
pub(super) fn mailbox(text: &[u8]) -> bool {
    let host = match text {
        [b'"', rest @ ..] => quoted(rest),
        text => atoms(text),
    };
    host.and_then(|rest| rest.strip_prefix(b"@"))
        .is_some_and(|host| host.is_empty() || labels(host))
}

/// What follows the end of a quoted text.
fn quoted(mut text: &[u8]) -> Option<&[u8]> {
    loop {
        text = match text {
            [b'"', rest @ ..] => return Some(rest),
            [b'\\', 1..=9 | 11 | 12 | 14..=127, rest @ ..] => rest,
            [b'\\', ..] => return None,
            [1..=8 | 11 | 12 | 14..=33 | 35..=127, rest @ ..] => rest,
            _ => return None,
        };
    }
}

/// What follows atoms with single dots between them.
fn atoms(text: &[u8]) -> Option<&[u8]> {
    let (mut local, mut rest) = (Vec::new(), text);
    loop {
        rest = match rest {
            // An escaped character can stand outside of quotes too.
            [b'\\', c, rest @ ..] => {
                local.push(*c);
                rest
            }
            [b'\\'] => return None,
            [c, rest @ ..] if c.is_ascii_alphanumeric() || b"!#$%&'*+-/=?^_`{|}~.".contains(c) => {
                local.push(*c);
                rest
            }
            _ => break,
        };
    }
    let sound = local.split(|b| *b == b'.').all(|atom| !atom.is_empty());
    sound.then_some(rest)
}

/// What a percent sign can stand for.
#[derive(Clone, Copy, PartialEq)]
enum Part {
    Host,
    Zone,
    Other,
}

fn in_host(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b"!\"$&'()*+,-.:;<=>[]_~".contains(&b)
}

fn unescape(text: &str, part: Part) -> Option<Vec<u8>> {
    let (mut out, mut rest) = (Vec::new(), text.as_bytes());
    while let [b, after @ ..] = rest {
        rest = after;
        if *b != b'%' {
            if part != Part::Other && !in_host(*b) {
                return None;
            }
            out.push(*b);
            continue;
        }
        let [high, low, after @ ..] = rest else {
            return None;
        };
        let digit = |b: u8| (b as char).to_digit(16);
        let byte = (digit(*high)? << 4 | digit(*low)?) as u8;
        rest = after;
        let sound = match part {
            Part::Host => byte >= 0x80,
            Part::Zone => byte == b' ' || in_host(byte),
            Part::Other => true,
        };
        if !sound && byte != b'%' {
            return None;
        }
        out.push(byte);
    }
    Some(out)
}

/// Whether a text is a URI whose host, if any, is a domain or an address.
pub(super) fn uri(text: &str) -> bool {
    parts(text).is_some_and(|host| domain(&host, false))
}

/// The host of a sound URI, which can be empty.
fn parts(text: &str) -> Option<Vec<u8>> {
    let (text, fragment) = text.split_once('#').unwrap_or((text, ""));
    if text.bytes().any(|b| b.is_ascii_control()) {
        return None;
    }
    unescape(fragment, Part::Other)?;
    let (scheme, rest) = scheme(text)?;
    let rest = rest.split_once('?').map_or(rest, |(rest, _)| rest);
    if !rest.starts_with('/') {
        if !scheme.is_empty() {
            return Some(Vec::new());
        }
        if rest.split('/').next().unwrap_or_default().contains(':') {
            return None;
        }
    }
    let mut path = rest;
    let mut host = Vec::new();
    if let Some(authority) = rest.strip_prefix("//")
        && (!scheme.is_empty() || !authority.starts_with('/'))
    {
        let at = authority.find('/').unwrap_or(authority.len());
        let (named, after) = authority.split_at(at);
        path = after;
        let named = match named.rsplit_once('@') {
            None => named,
            Some((user, named)) => {
                let allowed =
                    |b: u8| b.is_ascii_alphanumeric() || b"-._:~!$&'()*+,;=%@".contains(&b);
                user.bytes().all(allowed).then_some(())?;
                unescape(user, Part::Other)?;
                named
            }
        };
        host = host_of(&scheme, named)?;
    }
    unescape(path, Part::Other)?;
    Some(host)
}

fn scheme(text: &str) -> Option<(String, &str)> {
    let end = text.find(|c: char| !(c.is_ascii_alphanumeric() || "+-.".contains(c)));
    match end {
        Some(0) if text.starts_with(':') => None,
        Some(at)
            if text[at..].starts_with(':')
                && text.starts_with(|c: char| c.is_ascii_alphabetic()) =>
        {
            Some((text[..at].to_ascii_lowercase(), &text[at + 1..]))
        }
        _ => Some((String::new(), text)),
    }
}

fn port(text: &str) -> Option<()> {
    let digits = text.strip_prefix(':').unwrap_or(text);
    (text.is_empty() || digits.len() < text.len() && digits.bytes().all(|b| b.is_ascii_digit()))
        .then_some(())
}

fn host_of(scheme: &str, text: &str) -> Option<Vec<u8>> {
    match text.rfind('[') {
        Some(0) => {
            let (inner, after) = text[1..].rsplit_once(']')?;
            port(after)?;
            let (address, zone) = inner.split_at(inner.find("%25").unwrap_or(inner.len()));
            let (address, zone) = (unescape(address, Part::Host)?, unescape(zone, Part::Zone)?);
            std::str::from_utf8(&address)
                .ok()?
                .parse::<Ipv6Addr>()
                .ok()?;
            if zone == b"%" {
                return None;
            }
            Some([b"[", &address[..], &zone, b"]", after.as_bytes()].concat())
        }
        Some(_) => None,
        None => {
            // Only the web schemes forbid more than one colon.
            let colon = if matches!(scheme, "http" | "https") {
                text.find(':')
            } else {
                text.rfind(':')
            };
            port(colon.map_or("", |at| &text[at..]))?;
            unescape(text, Part::Host)
        }
    }
}
