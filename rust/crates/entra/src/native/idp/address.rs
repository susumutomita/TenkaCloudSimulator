//! Addresses on this computer, and the local stand-ins of public ones.
use regex::Regex;
use std::{net::Ipv4Addr, sync::LazyLock};

const LONGEST: usize = 384;
/// The directory stores no longer reply URL.
const LONGEST_REPLY: usize = 256;
const LOOPBACK: &str = "https://127.0.0.1";

fn fixed(pattern: &str) -> Regex {
    Regex::new(pattern).expect("a constant pattern")
}

/// Decodes a path whose escapes are those that everyone would write. Another
/// spelling of the same path is not accepted.
pub fn plain_path(raw: &str) -> Option<Vec<u8>> {
    let bare = |b: u8| b.is_ascii_alphanumeric() || b"-_.~$&+,/:;=@".contains(&b);
    let mut decoded = Vec::with_capacity(raw.len());
    let mut bytes = raw.bytes();
    while let Some(byte) = bytes.next() {
        if bare(byte) {
            decoded.push(byte);
            continue;
        }
        let mut digit = || match bytes.next()? {
            b @ b'0'..=b'9' => Some(b - b'0'),
            b @ b'A'..=b'F' => Some(b - b'A' + 10),
            _ => None,
        };
        let value = (byte == b'%').then(|| Some(digit()? << 4 | digit()?))??;
        if bare(value) {
            return None;
        }
        decoded.push(value);
    }
    Some(decoded)
}

/// Accepts only `https://127.0.0.1:PORT`, and with `path` only a plain path
/// after it. Returns the origin.
pub fn loopback(raw: &str, path: bool) -> Result<&str, &'static str> {
    let wrong = "an exact numeric-loopback HTTPS URL is required";
    let rest = raw.strip_prefix(LOOPBACK).ok_or(wrong)?;
    let rest = rest.strip_prefix(':').ok_or(wrong)?;
    let (port, place) = rest.split_at(rest.find('/').unwrap_or(rest.len()));
    if port.is_empty()
        || !port.bytes().all(|b| b.is_ascii_digit())
        || plain_path(place).is_none()
        || raw.len() > LONGEST
    {
        return Err(wrong);
    }
    if !port
        .parse::<u16>()
        .is_ok_and(|n| n > 0 && n.to_string() == port)
    {
        return Err("an exact numeric-loopback HTTPS port is required");
    }
    if !path {
        return if place.is_empty() {
            Ok(raw)
        } else {
            Err("origin must not contain a path")
        };
    }
    let segments = place.strip_prefix('/').unwrap_or_default();
    let segments = segments.strip_suffix('/').unwrap_or(segments);
    let plain = |segment: &str| {
        !segment.is_empty()
            && segment
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"_.~-".contains(&b))
    };
    if !segments.split('/').all(plain) {
        return Err("a bounded exact local HTTPS path is required");
    }
    if segments.split('/').any(|s| matches!(s, "." | "..")) {
        return Err("dot-segments are not permitted");
    }
    Ok(&raw[..raw.len() - place.len()])
}

/// An entity ID is a label that nothing looks up.
pub fn entity_id(text: &str) -> bool {
    static URN: LazyLock<Regex> =
        LazyLock::new(|| fixed("^urn:[A-Za-z][A-Za-z0-9_.-]*:[A-Za-z0-9_.:~-]+$"));
    text.len() <= 256 && (URN.is_match(text) || loopback(text, true).is_ok())
}

/// Where an answer goes. The recipient is what the application calls itself,
/// and the address is where the browser goes. They differ only for a public
/// reply URL with a local stand-in.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Destination {
    pub recipient: String,
    pub address: String,
}

/// Where this computer serves the reply URLs of a public host.
#[derive(Clone, Debug)]
pub struct LocalReply {
    host: Regex,
    /// Without a port it takes the port of the request.
    origin: String,
    path: String,
}

/// One label of a public host name.
const LABEL: &str = "[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?";
/// As in a reply URL, the last label starts with a letter.
const LAST: &str = "[A-Za-z](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?";

impl LocalReply {
    /// Reads `PUBLIC=LOCAL`, for example
    /// `https://*.login.example=https://127.0.0.1:9443/*`. The asterisk stands
    /// for one label of the public host, in lower case. The host must be one
    /// that a reply URL can have. A local address without a port accepts the
    /// port of the request, as Entra does for localhost redirect URIs.
    pub fn parse(text: &str) -> Result<Self, String> {
        Self::read(text).ok_or_else(|| {
            "a local reply address has the form https://HOST=https://127.0.0.1:PORT/PATH, \
             with at most one asterisk on each side"
                .into()
        })
    }

    fn read(text: &str) -> Option<Self> {
        static HOST: LazyLock<Regex> =
            LazyLock::new(|| fixed(&format!(r"^(?:(?:\*|{LABEL})\.)+(?:\*|{LAST})$")));
        static TARGET: LazyLock<Regex> = LazyLock::new(|| {
            fixed(r"^(https://127\.0\.0\.1(?::[1-9][0-9]{0,4})?)((?:/[A-Za-z0-9_.~*-]+)*)$")
        });
        let (public, local) = text.split_once('=').unwrap_or((text, ""));
        let host = public.strip_prefix("https://")?;
        let target = TARGET.captures(local)?;
        let (origin, path) = (&target[1], &target[2]);
        let wild = host.matches('*').count();
        let named = HOST.is_match(host) || host.parse::<Ipv4Addr>().is_ok();
        let host = host.to_ascii_lowercase();
        if !named || format!(".{host}").contains(".xn--") || wild > 1 {
            return None;
        }
        // An address that is wrong with the shortest reply URL is wrong with
        // all. A sign-in needs a path, and without one here the reply URL has
        // it.
        let (port, place) = (
            if origin == LOOPBACK { ":1" } else { "" },
            if path.is_empty() { "/a" } else { "" },
        );
        let shortest = format!("{origin}{port}{}{place}", path.replace('*', "a"));
        if local.matches('*').count() != wild
            || public.len() + place.len() > LONGEST_REPLY
            || loopback(&shortest, true).is_err()
        {
            return None;
        }
        // The last number of an IPv4 address is not a label.
        let label = if host.ends_with('*') { LAST } else { LABEL };
        let pattern = regex::escape(&host).replace(r"\*", &format!("({label})"));
        Some(Self {
            host: Regex::new(&format!("^{pattern}$")).ok()?,
            origin: origin.into(),
            path: path.into(),
        })
    }

    /// Gives the local address of a registered public reply URL.
    fn translate(&self, registered: &str, requested: &str) -> Option<String> {
        let (scheme, rest) = registered.split_once("://")?;
        if !scheme.eq_ignore_ascii_case("https") || rest.contains('?') {
            return None;
        }
        let (host, place) = rest.split_at(rest.find('/').unwrap_or(rest.len()));
        let host = host.to_ascii_lowercase();
        let found = self.host.captures(&host)?;
        let origin = if self.origin == LOOPBACK {
            loopback(requested, true).ok()?
        } else {
            &self.origin
        };
        let path = match found.get(1) {
            Some(label) => self.path.replace('*', label.as_str()),
            None => self.path.clone(),
        };
        Some(format!("{origin}{path}{place}"))
    }
}

/// Finds the registered reply URL that a request asks for. Without a request
/// it is the first one. The browser only ever goes to another HTTPS address of
/// this computer.
pub fn destination(
    local: &[LocalReply],
    own: &str,
    registered: &[String],
    requested: &str,
) -> Option<Destination> {
    let first = requested.is_empty();
    let choices = if first { 1 } else { registered.len() };
    registered.iter().take(choices).find_map(|reply| {
        let stand_ins = local.iter().filter_map(|l| l.translate(reply, requested));
        let mut candidates = std::iter::once(reply.clone()).chain(stand_ins);
        candidates.find_map(|address| {
            let recipient = if first { reply } else { requested };
            let origin = loopback(&address, true).ok()?;
            (origin != own && (recipient == reply || recipient == address)).then(|| Destination {
                recipient: recipient.into(),
                address,
            })
        })
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_exact_loopback_addresses_pass() {
        assert_eq!(
            loopback("https://127.0.0.1:65535/a/b_.~-/", true),
            Ok("https://127.0.0.1:65535")
        );
        for wrong in [
            "https://127.0.0.1:65536/a",
            "https://127.0.0.1:080/a",
            "https://127.0.0.1:+80/a",
            "https://127.0.0.1/a",
            "https://127.0.0.1:80",
            "https://127.0.0.1:80/",
            "https://127.0.0.1:80//a",
            "https://127.0.0.1:80/a/../b",
            "https://127.0.0.1:80/a?",
            "https://127.0.0.1:80/a#b",
            "https://127.0.0.1:80/%61",
            "https://u@127.0.0.1:80/a",
            "HTTPS://127.0.0.1:80/a",
            "https://localhost:80/a",
        ] {
            assert!(loopback(wrong, true).is_err(), "{wrong}");
        }
    }

    #[test]
    fn a_public_reply_url_has_one_local_address() {
        let to = |rule: &str, registered: &str, requested: &str| {
            let local = [LocalReply::parse(rule).unwrap()];
            destination(
                &local,
                "https://127.0.0.1:1",
                &[registered.into()],
                requested,
            )
            .map(|to| to.address)
        };
        let rule = "https://*.login.example=https://127.0.0.1:9443/*";
        let registered = "https://Shop.login.example/acs";
        let local = "https://127.0.0.1:9443/shop/acs";
        assert_eq!(to(rule, registered, registered).as_deref(), Some(local));
        assert_eq!(to(rule, registered, local).as_deref(), Some(local));
        assert_eq!(to(rule, registered, "").as_deref(), Some(local));
        assert_eq!(
            to(rule, registered, "https://127.0.0.1:9443/other/acs"),
            None
        );
        assert_eq!(to(rule, "https://a.b.login.example/acs", ""), None);
        let any = "https://shop.example=https://127.0.0.1";
        let port = "https://127.0.0.1:7/acs";
        assert_eq!(
            to(any, "https://shop.example/acs", port).as_deref(),
            Some(port)
        );
        assert_eq!(to(any, "https://shop.example/acs", ""), None);
        for wrong in [
            "https://*=https://127.0.0.1:1/*",
            "https://*.a.example=https://127.0.0.1:1/",
            "https://*.*.example=https://127.0.0.1:1/**",
            "https://a.xn--p1ai=https://127.0.0.1:1",
            "https://a.example=https://127.0.0.1:0",
            "https://a.example=https://127.0.0.1:70000",
            "https://a.example=https://127.0.0.1:1/..",
        ] {
            assert!(LocalReply::parse(wrong).is_err(), "{wrong}");
        }
    }
}
