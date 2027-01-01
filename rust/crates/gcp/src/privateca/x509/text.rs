//! The texts in a certificate that name somebody: hosts, mailboxes and URIs, as
//! the packages net/url and net/mail of Go read them.
use super::Text;
use crate::message::quoted;
use std::net::{IpAddr, Ipv6Addr};

pub fn quote(text: &str) -> String {
    quoted(text, usize::MAX)
}

/// An IPv4 address that is written as an IPv6 one is an IPv4 one.
pub fn address(text: &str) -> Option<IpAddr> {
    Some(match text.parse().ok()? {
        IpAddr::V6(v6) => v6.to_ipv4_mapped().map_or(IpAddr::V6(v6), IpAddr::V4),
        v4 => v4,
    })
}
pub fn octets(address: IpAddr) -> Vec<u8> {
    match address {
        IpAddr::V4(v4) => v4.octets().into(),
        IpAddr::V6(v6) => v6.octets().into(),
    }
}
pub fn from_octets(octets: &[u8]) -> Option<IpAddr> {
    if let Ok(v4) = <[u8; 4]>::try_from(octets) {
        return Some(IpAddr::from(v4));
    }
    <[u8; 16]>::try_from(octets).ok().map(IpAddr::from)
}
pub fn is_mapped(address: &IpAddr) -> bool {
    matches!(address, IpAddr::V6(v6) if v6.to_ipv4_mapped().is_some())
}

/// The addresses that begin with these bits.
#[derive(Clone, Copy, Debug, PartialEq)]
pub struct Range {
    pub address: IpAddr,
    pub bits: u8,
}
impl Range {
    pub fn parse(text: &str) -> Option<Self> {
        let (address, bits) = text.split_once('/')?;
        let is_number = !bits.is_empty() && bits.bytes().all(|b| b.is_ascii_digit());
        let bits = bits.trim_start_matches('0');
        let bits: u32 = if bits.is_empty() {
            0
        } else {
            bits.parse().ok()?
        };
        let address: IpAddr = address.parse().ok()?;
        let most = if address.is_ipv4() { 32 } else { 128 };
        (is_number && bits <= most).then(|| Self::new(address, bits as u8))
    }
    /// Without the bits of the address behind these.
    fn new(address: IpAddr, bits: u8) -> Self {
        let cut = |mut octets: Vec<u8>| {
            for (octet, mask) in octets.iter_mut().zip(mask(bits)) {
                *octet &= mask;
            }
            octets
        };
        let address = from_octets(&cut(octets(address))).unwrap_or(address);
        Self { address, bits }
    }
    pub fn has(&self, other: &IpAddr) -> bool {
        self.address.is_ipv4() == other.is_ipv4() && Self::new(*other, self.bits) == *self
    }
    /// As a name constraint has it: the address and its mask.
    pub fn octets(&self) -> Vec<u8> {
        let address = octets(self.address);
        let mask = mask(self.bits).take(address.len()).collect();
        [address, mask].concat()
    }
    pub fn from_octets(octets: &[u8]) -> Option<(IpAddr, u8)> {
        let (address, mask) = octets.split_at(octets.len() / 2);
        let ones = |octets: &[u8]| octets.iter().map(|b| b.leading_ones()).sum::<u32>() as u8;
        let bits = ones(mask);
        let is_mask = self::mask(bits).take(mask.len()).eq(mask.iter().copied());
        is_mask.then_some((from_octets(address)?, bits))
    }
}
impl std::fmt::Display for Range {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}/{}", self.address, self.bits)
    }
}
fn mask(bits: u8) -> impl Iterator<Item = u8> {
    (0..16).map(move |i| match bits.saturating_sub(i * 8) {
        0 => 0,
        ones => !(0xff_u16 >> ones.min(8)) as u8,
    })
}

pub fn is_host(name: &str) -> bool {
    let is_word = |b: u8| b.is_ascii_alphanumeric() || b == b'-';
    let bare = name.strip_prefix("*.").unwrap_or(name);
    let mut labels = bare.split('.').rev();
    let Some(last) = labels.next() else {
        return false;
    };
    let is_label = |label: &str, is_last: bool| {
        let is_end = |b: u8| b.is_ascii_alphanumeric() || b == b'_' && !is_last;
        let bytes = label.as_bytes();
        (1..=63).contains(&bytes.len())
            && is_end(bytes[0])
            && is_end(bytes[bytes.len() - 1])
            && bytes.iter().all(|b| is_word(*b) || *b == b'_' && !is_last)
    };
    name.len() <= 253 && is_label(last, true) && labels.all(|label| is_label(label, false))
}

/// Whether a name in a certificate, or in a constraint for names, can be one of
/// a domain. Go takes more than a host name here.
pub fn is_domain(name: &str, is_constraint: bool) -> bool {
    let name = match name.strip_prefix('.') {
        Some(rest) if is_constraint => rest,
        Some(_) => return false,
        None if name.is_empty() => return true,
        None => name,
    };
    name.split('.').all(|label| !label.is_empty()) && name.bytes().all(|b| (33..=126).contains(&b))
}

/// Whether an e-mail address is nothing but a name, an @ and a domain.
pub fn is_mail(address: &str) -> bool {
    let is_atom = |text: &str| {
        let is_part =
            |c: char| !c.is_ascii() || c.is_ascii_graphic() && !"()<>[]:;@\\,\"".contains(c);
        !text.is_empty()
            && text
                .split('.')
                .all(|word| !word.is_empty() && word.chars().all(is_part))
    };
    let Some((local, domain)) = address.split_once('@') else {
        return false;
    };
    let literal = domain.strip_prefix('[').and_then(|d| d.strip_suffix(']'));
    let is_domain = literal.map_or_else(
        || is_atom(domain),
        |text| match text.strip_prefix("IPv6:") {
            Some(text) => text.parse::<Ipv6Addr>().is_ok() || address_v4(text),
            None => matches!(self::address(text), Some(IpAddr::V4(_))),
        },
    );
    is_atom(local) && is_domain
}
/// Go keeps an IPv4 address in the bytes of an IPv6 one.
fn address_v4(text: &str) -> bool {
    text.parse::<std::net::Ipv4Addr>().is_ok()
}

/// A mailbox of RFC 2821, with the domain in lower case.
#[derive(Clone, Debug, PartialEq)]
pub struct Mailbox {
    pub local: String,
    pub domain: String,
}
impl Mailbox {
    pub fn parse(text: &str) -> Option<Self> {
        let mut local = Vec::new();
        let mut rest = text.as_bytes();
        if let Some(quoted) = rest.strip_prefix(b"\"") {
            rest = quoted;
            loop {
                let (&byte, more) = rest.split_first()?;
                rest = more;
                match byte {
                    b'"' => break,
                    b'\\' => {
                        let (&byte, more) = rest.split_first()?;
                        if !matches!(byte, 1..=9 | 11 | 12 | 14..=127) {
                            return None;
                        }
                        local.push(byte);
                        rest = more;
                    }
                    1..=8 | 11 | 12 | 14..=31 | 32 | 33 | 35..=91 | 93..=127 => local.push(byte),
                    _ => return None,
                }
            }
        } else {
            while let Some((&byte, more)) = rest.split_first() {
                if byte == b'\\' {
                    let (&byte, more) = more.split_first()?;
                    local.push(byte);
                    rest = more;
                } else if byte.is_ascii_alphanumeric() || b"!#$%&'*+-/=?^_`{|}~.".contains(&byte) {
                    local.push(byte);
                    rest = more;
                } else {
                    break;
                }
            }
            if local.split(|b| *b == b'.').any(<[u8]>::is_empty) {
                return None;
            }
        }
        let domain = std::str::from_utf8(rest.strip_prefix(b"@")?).ok()?;
        if !is_domain(domain, false) || domain.contains('@') {
            return None;
        }
        Some(Self {
            local: String::from_utf8(local).ok()?,
            domain: domain.to_lowercase(),
        })
    }
}

/// Where a part of a URI is, which decides the characters that it has as such.
#[derive(Clone, Copy, PartialEq)]
enum Part {
    Path,
    Host,
    Zone,
    User,
    Fragment,
}
impl Part {
    fn escapes(self, byte: u8) -> bool {
        if byte.is_ascii_alphanumeric() || b"-_.~".contains(&byte) {
            return false;
        }
        let plain: &[u8] = match self {
            Self::Host | Self::Zone => b"!$&'()*+,;=:[]<>\"",
            Self::Path => b"$&+,/:;=@",
            Self::User => b"$&+,;=",
            Self::Fragment => b"$&+,/:;=?@!()*",
        };
        !plain.contains(&byte)
    }
    fn unescape(self, text: &[u8]) -> Text<Vec<u8>> {
        let wrong = |from: &[u8]| {
            let shown = String::from_utf8_lossy(&from[..from.len().min(3)]);
            format!("invalid URL escape {}", quote(&shown))
        };
        let is_host = matches!(self, Self::Host | Self::Zone);
        let (mut made, mut rest) = (Vec::new(), text);
        while let Some((&byte, more)) = rest.split_first() {
            if byte == b'%' {
                let digits = rest.get(1..3).and_then(|d| std::str::from_utf8(d).ok());
                let is_hex = digits.is_some_and(|d| d.bytes().all(|b| b.is_ascii_hexdigit()));
                let value = digits.and_then(|d| u8::from_str_radix(d, 16).ok());
                let Some(value) = value.filter(|_| is_hex) else {
                    return Err(wrong(rest));
                };
                let is_percent = value == b'%';
                let is_refused = match self {
                    Self::Host => value < 0x80 && !is_percent,
                    Self::Zone => !is_percent && value != b' ' && Self::Host.escapes(value),
                    _ => false,
                };
                if is_refused {
                    return Err(wrong(rest));
                }
                made.push(value);
                rest = &rest[3..];
                continue;
            }
            if is_host && byte < 0x80 && self.escapes(byte) {
                let shown = quote(&char::from(byte).to_string());
                return Err(format!("invalid character {shown} in host name"));
            }
            made.push(byte);
            rest = more;
        }
        Ok(made)
    }
    fn escape(self, bytes: &[u8]) -> String {
        let one = |byte: &u8| {
            if self.escapes(*byte) {
                format!("%{byte:02X}")
            } else {
                char::from(*byte).to_string()
            }
        };
        bytes.iter().map(one).collect()
    }
    /// The text again, as it was where that is a right way to write it.
    fn settle(self, text: &str) -> Text<String> {
        let made = self.escape(&self.unescape(text.as_bytes())?);
        let is_plain = |b: u8| b"!$&'()*+,;=:@[]%".contains(&b) || !self.escapes(b);
        Ok(if text.bytes().all(is_plain) {
            text.to_owned()
        } else {
            made
        })
    }
}

#[derive(Clone, Debug, Default, PartialEq)]
pub struct Uri {
    pub scheme: String,
    /// With the port, without an escape.
    pub host: String,
    /// As it is written again.
    pub text: String,
}

impl Uri {
    pub fn parse(text: &str) -> Text<Self> {
        let (whole, fragment) = text.split_once('#').unwrap_or((text, ""));
        let failed = |shown: &str, why: String| format!("parse {}: {why}", quote(shown));
        let mut uri = Self::before_fragment(whole).map_err(|why| failed(whole, why))?;
        if !fragment.is_empty() {
            let fragment = Part::Fragment.settle(fragment);
            uri.text += &format!("#{}", fragment.map_err(|why| failed(text, why))?);
        }
        Ok(uri)
    }

    fn before_fragment(text: &str) -> Text<Self> {
        if text.bytes().any(|b| b < b' ' || b == 0x7f) {
            return Err("net/url: invalid control character in URL".into());
        }
        let is_word = |b: u8| b.is_ascii_alphanumeric() || b"+-.".contains(&b);
        let (scheme, rest) = match text.find(|c: char| !c.is_ascii() || !is_word(c as u8)) {
            Some(0) if text.starts_with(':') => return Err("missing protocol scheme".into()),
            Some(end)
                if text[end..].starts_with(':') && text.as_bytes()[0].is_ascii_alphabetic() =>
            {
                (text[..end].to_lowercase(), &text[end + 1..])
            }
            _ => (String::new(), text),
        };
        let (rest, query) = match rest.split_once('?') {
            Some((rest, query)) => (rest, format!("?{query}")),
            None => (rest, String::new()),
        };
        let start = if scheme.is_empty() {
            String::new()
        } else {
            format!("{scheme}:")
        };
        let mut uri = Self {
            scheme,
            ..Self::default()
        };
        if !rest.starts_with('/') {
            if !uri.scheme.is_empty() {
                uri.text = format!("{start}{rest}{query}");
                return Ok(uri);
            }
            if rest
                .split('/')
                .next()
                .is_some_and(|first| first.contains(':'))
            {
                return Err("first path segment in URL cannot contain colon".into());
            }
        }
        let is_hosted =
            rest.starts_with("//") && (!uri.scheme.is_empty() || !rest.starts_with("///"));
        let (mut before, mut path) = (start, rest);
        if is_hosted {
            let end = rest[2..].find('/').map_or(rest.len(), |i| i + 2);
            path = &rest[end..];
            let (user, host) = authority(&uri.scheme, &rest[2..end])?;
            if !host.is_empty() || !path.is_empty() || user.is_some() {
                before += "//";
            }
            if let Some(user) = user {
                before += &format!("{user}@");
            }
            before += &Part::Host.escape(&host);
            uri.host = String::from_utf8_lossy(&host).into_owned();
        }
        let mut path = Part::Path.settle(path)?;
        if !is_hosted && path.starts_with("//") && !uri.scheme.is_empty() {
            path = format!("%2F{}", &path[1..]);
        }
        uri.text = format!("{before}{path}{query}");
        Ok(uri)
    }
}

/// The user, written again, and the host of an authority.
fn authority(scheme: &str, text: &str) -> Text<(Option<String>, Vec<u8>)> {
    let Some((user, host)) = text.rsplit_once('@') else {
        return Ok((None, host(scheme, text)?));
    };
    let host = self::host(scheme, host)?;
    let is_part = |b: u8| b.is_ascii_alphanumeric() || b"-._:~!$&'()*+,;=%@".contains(&b);
    if !user.bytes().all(is_part) {
        return Err("net/url: invalid userinfo".into());
    }
    let again =
        |part: &str| Ok::<_, String>(Part::User.escape(&Part::User.unescape(part.as_bytes())?));
    let user = match user.split_once(':') {
        Some((name, word)) => format!("{}:{}", again(name)?, again(word)?),
        None => again(user)?,
    };
    Ok((Some(user), host))
}

fn host(scheme: &str, text: &str) -> Text<Vec<u8>> {
    let port = |text: &str| {
        let digits = text.strip_prefix(':').unwrap_or(text);
        if text.is_empty() || text.starts_with(':') && digits.bytes().all(|b| b.is_ascii_digit()) {
            return Ok(());
        }
        Err(format!("invalid port {} after host", quote(text)))
    };
    if let Some(start) = text.rfind('[') {
        if start > 0 {
            return Err("invalid IP-literal".into());
        }
        let end = text.rfind(']').ok_or("missing ']' in host")?;
        port(&text[end + 1..])?;
        let name = &text[1..end];
        let (name, zone) = name.split_at(name.find("%25").unwrap_or(name.len()));
        let mut made = Part::Host.unescape(name.as_bytes())?;
        let is_v6 = std::str::from_utf8(&made).is_ok_and(|a| a.parse::<Ipv6Addr>().is_ok());
        let zone = Part::Zone.unescape(zone.as_bytes())?;
        made.extend(&zone);
        if !is_v6 || zone.len() == 1 {
            let shown = quote(&String::from_utf8_lossy(&made));
            return Err(format!(
                "invalid host: ParseAddr({shown}): unable to parse IP"
            ));
        }
        return Ok([b"[", &made[..], b"]", &text.as_bytes()[end + 1..]].concat());
    }
    if let (Some(first), Some(last)) = (text.find(':'), text.rfind(':')) {
        let is_strict = matches!(scheme, "http" | "https");
        port(&text[if is_strict { first } else { last }..])?;
    }
    Part::Host.unescape(text.as_bytes())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn texts_are_read_as_go_reads_them() {
        for (text, again) in [
            ("https://example.com/a", Some("https://example.com/a")),
            (
                "HTTPS://user:p%41@Example.com:1/a b?q=1 2#f f",
                Some("https://user:pA@Example.com:1/a%20b?q=1 2#f%20f"),
            ),
            ("mailto:a b@c", Some("mailto:a b@c")),
            ("urn:a:b", Some("urn:a:b")),
            ("spiffe://a/%2f", Some("spiffe://a/%2f")),
            ("file:///a", Some("file:///a")),
            ("x:///", Some("x:///")),
            ("x:/a", Some("x:/a")),
            ("http://[2001:db8::1]:80/", Some("http://[2001:db8::1]:80/")),
            ("http://a:b/", None),
            ("http://a/%zz", None),
            ("http://a b/", None),
            ("http://[1/", None),
            (":a", None),
        ] {
            assert_eq!(
                Uri::parse(text).ok().map(|u| u.text).as_deref(),
                again,
                "{text}"
            );
        }
        for (name, is_right) in [
            ("a.b", true),
            ("*.a_b.c", true),
            ("a_b", false),
            ("-a.b", false),
            ("a..b", false),
            ("", false),
            ("*", false),
        ] {
            assert_eq!(is_host(name), is_right, "{name}");
        }
        for (name, is_right) in [
            ("a@b.c", true),
            ("é@b", true),
            ("a.b@[192.0.2.1]", true),
            ("a@[IPv6:::1]", true),
            ("a", false),
            ("a@b@c", false),
            ("\"a\"@b", false),
            ("a..b@c", false),
            ("a@b (c)", false),
            (" a@b", false),
        ] {
            assert_eq!(is_mail(name), is_right, "{name}");
        }
        for (name, as_name, as_constraint) in [
            ("", true, true),
            ("a.b", true, true),
            (".a", false, true),
            ("a.", false, false),
            ("a b", false, false),
            (".", false, false),
        ] {
            assert_eq!(
                (is_domain(name, false), is_domain(name, true)),
                (as_name, as_constraint),
                "{name}"
            );
        }
        for (text, shown) in [
            ("192.0.2.77/24", Some("192.0.2.0/24")),
            ("2001:db8::1/032", Some("2001:db8::/32")),
            ("0.0.0.0/0", Some("0.0.0.0/0")),
            ("192.0.2.1", None),
            ("192.0.2.1/33", None),
            ("192.0.2.1/", None),
            ("192.0.2.1/+1", None),
        ] {
            let range = Range::parse(text);
            assert_eq!(range.map(|r| r.to_string()).as_deref(), shown, "{text}");
            if let Some(range) = range {
                assert_eq!(
                    Range::from_octets(&range.octets()),
                    Some((range.address, range.bits))
                );
            }
        }
        let boxed = |text| Mailbox::parse(text).map(|m| (m.local, m.domain));
        assert_eq!(boxed("\"a b\"@C"), Some(("a b".into(), "c".into())));
        assert_eq!(boxed("a\\@b@c"), Some(("a@b".into(), "c".into())));
        assert_eq!(
            (boxed(".a@b"), boxed("a"), boxed("a@b.")),
            (None, None, None)
        );
    }
}
