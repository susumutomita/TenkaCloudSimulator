//! Addresses of an application. They follow RFC 3986 with the international
//! characters of RFC 3987. An address is compared as text and never resolved.
use core::net::{Ipv4Addr, Ipv6Addr};

/// Characters in one address.
pub const MAX_CHARACTERS: usize = 256;
/// The 255 octets of RFC 1035, section 3.1, include the length of the first
/// label and the root.
const LONGEST_NAME: usize = 253;

/// The parts of an address that its rules look at.
struct Address<'a> {
    scheme: &'a str,
    /// The host without brackets and port.
    host: &'a str,
    port: Option<&'a str>,
    /// Something follows the scheme besides a query and a fragment.
    named: bool,
}

impl Address<'_> {
    fn secure(&self) -> bool {
        self.scheme.eq_ignore_ascii_case("https")
    }
    fn web(&self) -> bool {
        self.secure() || self.scheme.eq_ignore_ascii_case("http")
    }
    /// Every web address needs a host that a client can connect to.
    fn reachable(&self) -> bool {
        self.web()
            && (dns_name(self.host) || literal(self.host))
            && self
                .port
                .is_none_or(|port| port.parse::<u16>().is_ok_and(|port| port > 0))
    }
}

/// An absolute URI that names an application, such as an entity ID.
pub fn identifier(value: &str) -> bool {
    parse(value).is_some_and(|a| if a.web() { a.reachable() } else { a.named })
}

/// An HTTP or HTTPS address.
pub fn web(value: &str) -> bool {
    parse(value).is_some_and(|a| a.reachable())
}

/// Redirect URIs are exact. Plain HTTP is for this computer only, and a
/// wildcard would never match a request. Entra supports neither an IPv6 address
/// nor an international domain name, whose ASCII form has a label with xn--.
/// https://learn.microsoft.com/entra/identity-platform/reply-url
pub fn redirect(value: &str) -> bool {
    parse(value).is_some_and(|a| {
        a.reachable()
            && !value.contains(['[', '*', '#', '!', '$', '\'', '(', ')', ',', ';'])
            && !a.host.split('.').any(international_label)
            && (a.secure() || a.host.eq_ignore_ascii_case("localhost") || a.host == "127.0.0.1")
    })
}

fn international_label(label: &str) -> bool {
    label
        .get(..4)
        .is_some_and(|start| start.eq_ignore_ascii_case("xn--"))
}

/// A DNS name in ASCII. The last label starts with a letter, so that a wrong
/// IPv4 address is not a name.
pub fn dns_name(host: &str) -> bool {
    let label = |label: &str| {
        let bytes = label.as_bytes();
        (1..=63).contains(&bytes.len())
            && bytes
                .iter()
                .all(|b| b.is_ascii_alphanumeric() || *b == b'-')
            && bytes[0] != b'-'
            && bytes[bytes.len() - 1] != b'-'
    };
    let last = host.rsplit('.').next().unwrap_or_default();
    host.split('.').all(label) && last.starts_with(|c: char| c.is_ascii_alphabetic())
}

fn literal(host: &str) -> bool {
    host.parse::<Ipv4Addr>().is_ok() || host.parse::<Ipv6Addr>().is_ok()
}

/// The domain of an address that Graph accepts in an invitation. The name
/// before the @ has no period or hyphen at its ends. Characters outside ASCII
/// are not restricted further.
/// https://learn.microsoft.com/graph/api/resources/invitation
pub fn invited_domain(address: &str) -> Option<&str> {
    const BARRED: &str = "@ \t\n\x0c\r~!#$%^&*()+=[]{}\\/|;:\"<>?,";
    let (name, domain) = address.split_once('@')?;
    let valid = !name.is_empty()
        && !name.contains(|c| BARRED.contains(c))
        && !name.starts_with(['-', '.'])
        && !name.ends_with(['-', '.'])
        && domain.len() <= LONGEST_NAME
        && domain.contains('.')
        && dns_name(domain);
    valid.then_some(domain)
}

/// The grammar of RFC 3986, part by part. The authority is a host with an
/// optional port. It has no user and no escape.
fn parse(value: &str) -> Option<Address<'_>> {
    if value.chars().count() > MAX_CHARACTERS
        || !value.chars().all(|c| c.is_ascii() || international(c))
    {
        return None;
    }
    let (scheme, rest) = value.split_once(':')?;
    let valid = scheme.starts_with(|c: char| c.is_ascii_alphabetic())
        && scheme
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"+.-".contains(&b));
    let (rest, fragment) = rest.split_once('#').unwrap_or((rest, ""));
    let (rest, query) = rest.split_once('?').unwrap_or((rest, ""));
    if !valid || !written(query, b":@/?") || !written(fragment, b":@/?") {
        return None;
    }
    let mut address = Address {
        scheme,
        host: "",
        port: None,
        named: !rest.is_empty(),
    };
    let Some(rest) = rest.strip_prefix("//") else {
        return written(rest, b":@/").then_some(address);
    };
    let end = rest.find('/').unwrap_or(rest.len());
    let (authority, path) = rest.split_at(end);
    address.named = !rest.is_empty();
    (address.host, address.port) = host(authority)?;
    written(path, b":@/").then_some(address)
}

fn host(authority: &str) -> Option<(&str, Option<&str>)> {
    let (host, port) = if let Some(literal) = authority.strip_prefix('[') {
        let (host, port) = literal.split_once(']')?;
        host.parse::<Ipv6Addr>().ok()?;
        (host, port)
    } else {
        let (host, port) = authority.split_at(authority.find(':').unwrap_or(authority.len()));
        if !host.chars().all(unreserved) {
            return None;
        }
        (host, port)
    };
    if port.is_empty() {
        return Some((host, None));
    }
    let digits = port.strip_prefix(':')?;
    digits
        .bytes()
        .all(|b| b.is_ascii_digit())
        .then_some((host, Some(digits)))
}

/// A character of a host. The other parts permit these, too.
fn unreserved(c: char) -> bool {
    !c.is_ascii() || c.is_ascii_alphanumeric() || "._~!$&'()*+,;=-".contains(c)
}

/// The text has only permitted characters and complete escapes.
fn written(text: &str, more: &[u8]) -> bool {
    let mut rest = text.chars();
    while let Some(c) = rest.next() {
        let valid = if c == '%' {
            let mut digit = || rest.next().is_some_and(|c| c.is_ascii_hexdigit());
            digit() && digit()
        } else {
            unreserved(c) || c.is_ascii() && more.contains(&(c as u8))
        };
        if !valid {
            return false;
        }
    }
    true
}

/// The characters outside ASCII that RFC 3987 permits in a path. Of these, this
/// directory refuses spaces and text direction marks.
pub fn international(c: char) -> bool {
    const LAST: u32 = 0xFFFD; // of the 65,536 characters in a plane
    let direction = matches!(c, '\u{61c}' | '\u{200e}' | '\u{200f}' | '\u{202a}'..='\u{202e}' | '\u{2066}'..='\u{2069}');
    !c.is_whitespace()
        && !direction
        && match c as u32 {
            0xA0..=0xD7FF | 0xF900..=0xFDCF | 0xFDF0..=0xFFEF => true,
            0xE1000..=0xEFFFD => true,
            code @ 0x10000..0xE0000 => code & 0xFFFF <= LAST,
            _ => false,
        }
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::string::ToString;

    #[test]
    fn each_use_of_an_address_has_its_own_limits() {
        let uses = |value: &str| {
            let (identifier, web, redirect) = (identifier(value), web(value), redirect(value));
            assert!((identifier || !web) && (web || !redirect), "{value}");
            u8::from(identifier) + u8::from(web) + u8::from(redirect)
        };
        for (value, expected) in [
            ("urn:tides:one", 1),
            ("api://host:8080/a:b@c//d%C3?e/f?g#h/?", 1),
            ("api:///v1", 1),
            ("api://[2001:db8::1]:1/", 1),
            ("https://a.XN--BCHER-KVA/acs", 2),
            ("http://tides.example/acs", 2),
            ("https://[2001:db8::1]:65535/", 2),
            ("https://tides.example/#a", 2),
            ("HTTPS://Tides.example:1/a?b=%c3%89&c", 3),
            ("http://LocalHost:9000/in", 3),
            ("https://192.0.2.1/", 3),
            ("https://axn--b.example/acs", 3),
            ("https://a.example/\u{6f6e}\u{200d}\u{1F600}", 3),
            ("api://a@b/v1", 0),
            ("api://a:1:2/v1", 0),
            ("api://[127.0.0.1]/v1", 0),
            ("api://", 0),
            ("urn:", 0),
            ("urn:a%4", 0),
            ("urn:a#b#c", 0),
            ("https:acs", 0),
            ("https://tides.example:/", 0),
            ("https://tides.example:0/", 0),
            ("https://tides.example:65536/", 0),
            ("https://a.123/acs", 0),
            ("https://a.example/\u{202e}", 0),
        ] {
            assert_eq!(uses(value), expected, "{value}");
        }
        assert!(!identifier(&("urn:".to_string() + &"a".repeat(253))));
    }

    #[test]
    fn an_invited_name_follows_graph() {
        assert_eq!(invited_domain("o'neil@example.com"), Some("example.com"));
        for refused in ["a@b", ".a@b.c", "a-@b.c", "a@b@c.d", "a b@c.d", "@b.c"] {
            assert_eq!(invited_domain(refused), None, "{refused}");
        }
    }
}
