//! Signed requests in the forms of
//! https://docs.cloud.google.com/media-cdn/docs/generate-signatures.
use super::Tools;
use super::cache::seconds;
use super::model::{CdnPolicy, PublicKey};
use super::route::{Asked, normalize, parameters};
use super::unescape;
use alloc::{borrow::ToOwned, collections::BTreeMap, format, string::String, vec::Vec};
use core::net::IpAddr;

pub const REQUIRED: &str = "REQUIRE_SIGNATURES";
const SEGMENT: &str = "/edge-cache-token=";
const SIGNATURE_BYTES: usize = 64;

/// The keyset that must have signed a request of a route.
pub fn keyset(policy: Option<&CdnPolicy>) -> Option<&str> {
    policy
        .filter(|policy| policy.signed_request_mode == REQUIRED)
        .map(|policy| policy.signed_request_keyset.as_str())
}

/// A path without its signed component, and the component with what comes
/// before it. The component ends at the next slash.
pub struct Split<'a> {
    pub rest: String,
    pub signed: Option<Component<'a>>,
}

#[derive(Clone, Copy)]
pub struct Component<'a> {
    before: &'a str,
    token: &'a str,
}

pub fn without_token(path: &str) -> Split<'_> {
    let Some((before, after)) = path.split_once(SEGMENT) else {
        return Split {
            rest: path.into(),
            signed: None,
        };
    };
    let (token, rest) = after.split_once('/').unwrap_or((after, ""));
    Split {
        rest: format!("{before}/{rest}"),
        signed: (!token.is_empty()).then_some(Component { before, token }),
    }
}

/// A signature that a request carries.
#[derive(Default)]
pub struct Signature {
    fields: BTreeMap<String, String>,
    /// The texts that may be signed, one of which must be.
    signed: Vec<String>,
    value: Vec<u8>,
    malformed: bool,
}

impl Signature {
    /// Reads the signed fields, in the documented order, and the signature that
    /// ends them. It also returns the text that is signed.
    fn read<'a>(text: &'a str, separator: &str, tools: &Tools) -> (Self, &'a str) {
        let (signed, last) = match text.split_once(&format!("{separator}Signature=")) {
            Some((signed, last)) => (signed, Some(last)),
            None => (text, None),
        };
        let mut out = Self {
            malformed: true,
            ..Self::default()
        };
        let mut names = Vec::new();
        for part in signed.split(separator) {
            let (name, value) = part.split_once('=').unwrap_or((part, ""));
            if value.is_empty() || out.fields.contains_key(name) {
                return (out, "");
            }
            out.fields.insert(name.into(), value.into());
            if !matches!(name, "HeaderName" | "HeaderValue" | "IPRanges") {
                names.push(name);
            }
        }
        if names.first() == Some(&"URLPrefix") {
            names.remove(0);
        }
        let prefix = format!("URLPrefix={}{separator}", out.field("URLPrefix"));
        let start = format!("Expires={}{separator}KeyName=", out.field("Expires"));
        let value = last.and_then(|last| {
            let decoded = unescape(last, false).and_then(|raw| String::from_utf8(raw).ok());
            (tools.base64)(decoded.as_deref().unwrap_or(last).trim_end_matches('='))
        });
        let named = out.fields.contains_key("HeaderName");
        out.malformed = value.as_ref().is_none_or(|v| v.len() != SIGNATURE_BYTES)
            || names != ["Expires", "KeyName"]
            || !signed
                .strip_prefix(&prefix)
                .unwrap_or(signed)
                .starts_with(&start)
            || out.fields.contains_key("HeaderValue") && !named;
        out.value = value.unwrap_or_default();
        (out, signed)
    }

    fn field(&self, name: &str) -> &str {
        self.fields.get(name).map_or("", String::as_str)
    }

    /// Finds the signature of a request and removes it from its URL. raw is the
    /// path as it was sent, without the signed component.
    pub fn of(
        asked: &mut Asked<'_>,
        raw: &str,
        component: Option<Component<'_>>,
        tools: &Tools,
    ) -> Option<Self> {
        let origins = ["https", "http"].map(|scheme| format!("{scheme}://{}", asked.host));
        if let Some(Component { before, token }) = component {
            let (mut out, signed) = Self::read(token, "&", tools);
            out.signed = origins
                .iter()
                .map(|origin| format!("{origin}{before}{SEGMENT}{signed}"))
                .collect();
            // The component gives access to what is below it, also after dot
            // segments.
            out.malformed = out.malformed
                || !out.field("URLPrefix").is_empty()
                || !asked.path.starts_with(&normalize(&format!("{before}/")));
            return Some(out);
        }
        let at = parameters(&asked.query)
            .iter()
            .position(|p| p.name == b"URLPrefix" || p.name == b"Expires");
        if let Some(at) = at {
            let query = core::mem::take(&mut asked.query);
            let list: Vec<&str> = query.split('&').filter(|text| !text.is_empty()).collect();
            let text = list[at..].join("&");
            let (mut out, signed) = Self::read(&text, "&", tools);
            out.signed = if out.fields.contains_key("URLPrefix") {
                Vec::from([signed.to_owned()])
            } else {
                let all = query.split("&Signature=").next().unwrap_or_default();
                origins
                    .iter()
                    .map(|origin| format!("{origin}{raw}?{all}"))
                    .collect()
            };
            asked.query = list[..at].join("&");
            out.check_prefix(asked, tools);
            return Some(out);
        }
        let lines: Vec<String> = asked
            .headers
            .all("cookie")
            .map(|line| String::from_utf8_lossy(line).into_owned())
            .collect();
        let value = lines
            .iter()
            .flat_map(|line| line.split(';'))
            .find_map(|text| text.trim().strip_prefix("Edge-Cache-Cookie="))?;
        let (mut out, signed) = Self::read(value.trim_matches('"'), ":", tools);
        out.signed = Vec::from([signed.to_owned()]);
        out.malformed = out.malformed || out.field("URLPrefix").is_empty();
        out.check_prefix(asked, tools);
        Some(out)
    }

    /// Checks that the URL begins with the signed prefix, if there is one. Only
    /// the host and the path of the prefix count, and no port.
    fn check_prefix(&mut self, asked: &Asked<'_>, tools: &Tools) {
        let Some(encoded) = self.fields.get("URLPrefix").filter(|_| !self.malformed) else {
            return;
        };
        let covers = || {
            let prefix = (tools.base64)(encoded.trim_end_matches('='))?;
            let prefix = core::str::from_utf8(&prefix).ok()?;
            let (scheme, rest) = prefix.split_once("://")?;
            let (host, path) = rest.split_once('/').unwrap_or((rest, ""));
            let host = host.rsplit_once(':').map_or(host, |(host, _)| host);
            let mut address = asked.path.clone();
            if !asked.query.is_empty() {
                address = format!("{address}?{}", asked.query);
            }
            let same = crate::policy::lower(host) == asked.host;
            (matches!(scheme, "https" | "http") && same)
                .then(|| address.starts_with(&format!("/{path}")))
        };
        self.malformed = covers() != Some(true);
    }

    /// Why the signature does not give access.
    pub fn refusal(
        &self,
        asked: &Asked<'_>,
        policy: &CdnPolicy,
        keyset: (&str, &[PublicKey]),
        now: i64,
        client: Option<IpAddr>,
        tools: &Tools,
    ) -> Option<&'static str> {
        if self.malformed {
            return Some("The signature is malformed or does not cover this URL.");
        }
        let (name, keys) = keyset;
        if self.field("KeyName") != name {
            return Some("KeyName is not the name of the keyset of the route.");
        }
        let expires = self.field("Expires").parse::<i64>().ok();
        let Some(expires) = expires.filter(|expires| now <= *expires) else {
            return Some("The signature has expired.");
        };
        let most = seconds(&policy.signed_request_maximum_expiration_ttl);
        if most.is_some_and(|most| expires.saturating_sub(now) > most) {
            return Some(
                "The signature expires later than signedRequestMaximumExpirationTtl allows.",
            );
        }
        let verified = keys.iter().filter_map(|key| key.bytes(tools)).any(|key| {
            let mut signed = self.signed.iter();
            signed.any(|text| (tools.verify)(&key, text.as_bytes(), &self.value))
        });
        if !verified {
            return Some("No public key of the keyset verifies the signature.");
        }
        if let Some(name) = self.fields.get("HeaderName") {
            let value = asked.header(name);
            let bound = self.fields.get("HeaderValue");
            let bound =
                bound.map(|text| unescape(text, false).unwrap_or_else(|| text.as_bytes().into()));
            if value.is_none()
                || name.bytes().any(|b| b.is_ascii_uppercase())
                || bound.is_some() && value != bound
            {
                return Some("The request does not have the signed header.");
            }
        }
        if let Some(encoded) = self.fields.get("IPRanges") {
            let text = (tools.base64)(encoded.trim_end_matches('='));
            let text = text.and_then(|raw| String::from_utf8(raw).ok());
            let ranges: Vec<&str> = text.iter().flat_map(|text| text.split(',')).collect();
            if ranges.len() > 5 || !ranges.iter().any(|range| contains(range, client)) {
                return Some("The address of the client is not in the signed IPRanges.");
            }
        }
        None
    }
}

pub const UNSIGNED: &str = "The route requires a signed request and this one has no signature.";

/// Whether an address is in a range such as 192.0.2.0/24. An IPv4 address in
/// the form of IPv6 is in no range of IPv4.
fn contains(range: &str, client: Option<IpAddr>) -> bool {
    let bits = |text: &str| {
        let plain = text.len() == 1 || !text.starts_with('0');
        let digits = text.bytes().all(|b| b.is_ascii_digit());
        text.parse::<u32>().ok().filter(|_| plain && digits)
    };
    let Some((address, count)) = range.rsplit_once('/') else {
        return false;
    };
    let same = |a: u128, b: u128, width: u32| {
        bits(count).is_some_and(|n| n <= width && (n == 0 || (a ^ b) >> (width - n) == 0))
    };
    match (address.parse(), client.map(|client| client.to_canonical())) {
        (Ok(IpAddr::V4(a)), Some(IpAddr::V4(b))) => {
            same(a.to_bits().into(), b.to_bits().into(), 32)
        }
        (Ok(IpAddr::V6(a)), Some(IpAddr::V6(b))) => same(a.to_bits(), b.to_bits(), 128),
        _ => false,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use core::net::{Ipv4Addr, Ipv6Addr};

    #[test]
    fn ranges_hold_the_addresses_of_their_family() {
        let v4 = Some(IpAddr::V4(Ipv4Addr::new(192, 0, 2, 7)));
        let v6 = Some(IpAddr::V6(Ipv6Addr::LOCALHOST));
        for (range, client, wanted) in [
            ("192.0.2.9/24", v4, true),
            ("0.0.0.0/0", v4, true),
            ("192.0.2.7/32", v4, true),
            ("192.0.2.6/32", v4, false),
            ("192.0.2.0/024", v4, false),
            ("192.0.2.0/33", v4, false),
            ("::ffff:192.0.2.7/96", v4, false),
            ("::/0", v6, true),
            ("::1/128", v6, true),
            ("::2/127", v6, false),
            ("::/0", v4, false),
            ("::/0", None, false),
        ] {
            assert_eq!(contains(range, client), wanted, "{range} {client:?}");
        }
    }

    #[test]
    fn a_signed_component_ends_at_the_next_slash() {
        let split = without_token("/vip/edge-cache-token=a=1&b/x/edge-cache-token=c");
        assert_eq!(split.rest, "/vip/x/edge-cache-token=c");
        let component = split.signed.unwrap();
        assert_eq!((component.before, component.token), ("/vip", "a=1&b"));
        assert!(without_token("/a/edge-cache-token=").signed.is_none());
    }
}
