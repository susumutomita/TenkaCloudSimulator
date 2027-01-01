//! What application gateways and firewalls accept as host names, paths,
//! addresses, secrets, capacities and tiers.
use core::net::Ipv6Addr;

/// Whether a text is a host name, with the wildcards `*` and `?` if they are
/// allowed.
pub fn site_name(host: &str, wildcards: bool) -> bool {
    (1..=253).contains(&host.len())
        && host.bytes().all(|b| {
            b.is_ascii_alphanumeric()
                || matches!(b, b'.' | b'-' | b'_')
                || wildcards && matches!(b, b'*' | b'?')
        })
}

/// Whether a path starts with a slash and has a wildcard only at its end.
pub fn path_pattern(path: &str) -> bool {
    path.starts_with('/')
        && !path
            .strip_suffix('*')
            .unwrap_or(path)
            .contains(['*', '?', '#'])
}

/// Whether a text is the ID of a secret in a vault, with or without a version.
pub fn vault_secret(id: &str) -> bool {
    let word = |text: &str, low: usize, high: usize| {
        (low..=high).contains(&text.len())
            && text.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
    };
    let version = |text: &str| {
        text.len() == 32 && text.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
    };
    let parts = id
        .strip_prefix("https://")
        .and_then(|rest| rest.split_once(".vault.azure.net/secrets/"));
    let Some((vault, secret)) = parts else {
        return false;
    };
    let secret = secret.strip_suffix('/').unwrap_or(secret);
    let (name, fits) = match secret.split_once('/') {
        Some((name, text)) => (name, version(text)),
        None => (secret, true),
    };
    fits && word(vault, 3, 24) && word(name, 1, 127)
}

/// Whether every percent sign starts an escape that may stand there.
fn escapes(text: &str, allowed: impl Fn(u8) -> bool) -> bool {
    text.split('%').skip(1).all(|rest| {
        rest.get(..2)
            .filter(|hex| hex.bytes().all(|b| b.is_ascii_hexdigit()))
            .and_then(|hex| u8::from_str_radix(hex, 16).ok())
            .is_some_and(&allowed)
    })
}

/// Whether a byte can stand in the host of an address as it is.
fn plain(byte: u8) -> bool {
    byte.is_ascii_alphanumeric() || b"!\"$&'()*+,-.:;<=>[]_~".contains(&byte)
}

fn host_text(text: &str) -> bool {
    text.bytes().all(|b| !b.is_ascii() || b == b'%' || plain(b))
}

fn port(text: &str) -> bool {
    text.is_empty()
        || text
            .strip_prefix(':')
            .is_some_and(|digits| digits.bytes().all(|b| b.is_ascii_digit()))
}

fn host(text: &str) -> bool {
    match text.rfind('[') {
        // Brackets hold an address of IPv6, which may name a zone.
        Some(0) => text[1..].rsplit_once(']').is_some_and(|(inside, after)| {
            let (address, zone) = match inside.split_once("%25") {
                Some((address, zone)) => (address, Some(zone)),
                None => (inside, None),
            };
            port(after)
                && address.parse::<Ipv6Addr>().is_ok()
                && zone.is_none_or(|zone| {
                    !zone.is_empty()
                        && host_text(zone)
                        && escapes(zone, |b| matches!(b, b'%' | b' ') || plain(b))
                })
        }),
        Some(_) => false,
        None => {
            port(&text[text.find(':').unwrap_or(text.len())..])
                && host_text(text)
                && escapes(text, |b| b == b'%' || !b.is_ascii())
        }
    }
}

fn user(text: &str) -> bool {
    text.bytes()
        .all(|b| b.is_ascii_alphanumeric() || b"-._:~!$&'()*+,;=%@".contains(&b))
        && escapes(text, |_| true)
}

/// Whether a text is an absolute address of HTTP or HTTPS with a host.
pub fn web_address(text: &str) -> bool {
    let (address, fragment) = text.split_once('#').unwrap_or((text, ""));
    let address = address.split('?').next().unwrap_or_default();
    let Some((scheme, rest)) = address.split_once("://") else {
        return false;
    };
    let end = rest.find('/').unwrap_or(rest.len());
    let (authority, path) = rest.split_at(end);
    let (login, site) = match authority.rsplit_once('@') {
        Some((login, site)) => (login, site),
        None => ("", authority),
    };
    // A control character is refused even where the query is not read.
    !text
        .split('#')
        .next()
        .unwrap_or_default()
        .bytes()
        .any(|b| b.is_ascii_control())
        && (scheme.eq_ignore_ascii_case("http") || scheme.eq_ignore_ascii_case("https"))
        && !site.is_empty()
        && host(site)
        && user(login)
        && escapes(path, |_| true)
        && escapes(fragment, |_| true)
}

/// The instances of an application gateway: either the fixed capacity of its
/// SKU, or the lowest and highest number for automatic scaling.
pub fn capacity(
    fixed: Option<i64>,
    lowest: Option<i64>,
    highest: Option<i64>,
) -> Result<(), &'static str> {
    if fixed.is_some() == lowest.is_some() {
        return Err(
            "An application gateway needs either a capacity in the SKU or an autoscaleConfiguration.",
        );
    }
    if fixed.is_some_and(|n| !(1..=125).contains(&n)) {
        return Err("Member 'properties.sku.capacity' must be between 1 and 125.");
    }
    let low = lowest.unwrap_or_default();
    if low > 100 || highest.is_some_and(|high| high > 125 || high < low) {
        return Err(
            "The autoscaleConfiguration needs a minCapacity of at most 100, and a maxCapacity from it to 125.",
        );
    }
    Ok(())
}

/// Whether a firewall policy of a tier works with a firewall of another tier:
/// a Standard policy works with a Premium firewall.
pub fn policy_supports(policy: &str, firewall: &str) -> bool {
    policy == firewall || policy == "Standard" && firewall == "Premium"
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::string::String;

    #[test]
    fn names_paths_and_secrets() {
        assert!(site_name("*.contoso.com", true) && !site_name("*.contoso.com", false));
        assert!(!site_name("", true) && !site_name("a b", true));
        assert!(!site_name(&"a".repeat(254), false));
        for path in ["/", "/*", "/images/*", "/a b"] {
            assert!(path_pattern(path), "{path}");
        }
        for path in ["", "a", "*", "/*/a", "/**", "/a?b", "/a#"] {
            assert!(!path_pattern(path), "{path}");
        }
        let id = "https://my-vault.vault.azure.net/secrets/site";
        let version = "0123456789abcdef".repeat(2);
        for end in [String::new(), "/".into(), ["/", &version].concat()] {
            assert!(vault_secret(&[id, &end].concat()), "{end}");
        }
        for end in ["//", "/0123", "_", "/0123456789ABCDEF0123456789ABCDEF"] {
            assert!(!vault_secret(&[id, end].concat()), "{end}");
        }
        assert!(!vault_secret("https://ab.vault.azure.net/secrets/site"));
    }

    #[test]
    fn web_addresses() {
        for text in [
            "https://contoso.com",
            "HTTP://contoso.com:8080/a b?q=%zz#x",
            "https://user:p@ss@contoso.com/",
            "https://[fe80::1%25eth0]:443/%41",
            "https://:80",
            "https://ünicode.example",
            "https://a%25b",
        ] {
            assert!(web_address(text), "{text}");
        }
        for text in [
            "",
            "contoso.com",
            "ftp://contoso.com",
            "https:/contoso.com",
            "https:///a",
            "https://a:b",
            "https://a:1:2",
            "https://a b",
            "https://a/%4",
            "https://a#%",
            "https://a\u{7f}",
            "https://[::1",
            "https://[1.2.3.4]",
            "https://x[::1]",
            "https://%41",
            "https://a^b@c",
        ] {
            assert!(!web_address(text), "{text}");
        }
    }

    #[test]
    fn capacities_and_tiers() {
        assert!(capacity(Some(1), None, None).is_ok() && capacity(None, Some(0), None).is_ok());
        assert!(capacity(None, Some(2), Some(125)).is_ok());
        for (fixed, low, high) in [
            (None, None, None),
            (Some(1), Some(1), None),
            (Some(126), None, None),
            (None, Some(101), None),
            (None, Some(3), Some(2)),
            (None, Some(3), Some(126)),
        ] {
            assert!(capacity(fixed, low, high).is_err());
        }
        assert!(policy_supports("Standard", "Premium") && !policy_supports("Premium", "Standard"));
    }
}
