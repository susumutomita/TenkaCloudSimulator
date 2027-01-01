//! Addresses on this computer, as somebody registered them. They stay exact texts:
//! nothing resolves a host, follows a redirect or repairs a path.
use crate::{browser::target, form::Form};
use std::net::IpAddr;

/// The longest registered address.
pub const LONGEST: usize = 1024;

/// An address with a numeric loopback host and a port.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Local {
    pub secure: bool,
    pub host: IpAddr,
    pub port: u16,
    /// The scheme, the host and the port.
    pub origin: String,
    /// The path and the query.
    pub target: String,
}

pub fn printable(text: &str, longest: usize) -> bool {
    !text.is_empty() && text.len() <= longest && text.bytes().all(|b| b.is_ascii_graphic())
}

/// Reads such an address. Only one that answers a browser may have a query.
pub fn local(raw: &str, query_allowed: bool) -> Option<Local> {
    let (secure, rest) = match raw.strip_prefix("https://") {
        Some(rest) => (true, rest),
        None => (false, raw.strip_prefix("http://")?),
    };
    if !printable(raw, LONGEST) || raw.contains(['#', '\\']) {
        return None;
    }
    let (authority, target) = rest.split_at(rest.find('/')?);
    let (path, query) = match target.split_once('?') {
        Some((_, "")) => return None,
        Some((path, query)) => (path, Some(query)),
        None => (target, None),
    };
    let (host, port) = authority.rsplit_once(':')?;
    let port: u16 = port.parse().ok().filter(|port| *port != 0)?;
    let host: IpAddr = host
        .trim_start_matches('[')
        .trim_end_matches(']')
        .parse()
        .ok()?;
    let written = match host {
        IpAddr::V4(host) => format!("{host}:{port}"),
        IpAddr::V6(host) => format!("[{host}]:{port}"),
    };
    let plain = path.find("//").is_none()
        && path.split('/').all(|part| part != "." && part != "..")
        && target::decoded(path).is_some_and(|text| text == path && target::ordinary(path, &text));
    if !host.is_loopback() || written != authority || !plain || query.is_some() && !query_allowed {
        return None;
    }
    let fields = Form::parse(query.unwrap_or_default())?;
    let right = fields.iter().all(|(name, values)| {
        printable(name, LONGEST)
            && matches!(values, [value] if !value.chars().any(|c| c < ' ' || c == '\u{7f}'))
            && !ANSWERS.contains(&name.to_ascii_lowercase().as_str())
    });
    let scheme = if secure { "https" } else { "http" };
    right.then(|| Local {
        secure,
        host,
        port,
        origin: format!("{scheme}://{authority}"),
        target: target.into(),
    })
}

/// The parameters of an answer, which no address may already have.
const ANSWERS: [&str; 7] = [
    "code",
    "state",
    "error",
    "error_description",
    "error_uri",
    "iss",
    "session_state",
];

/// Whether the page that ends a sign-in or a sign-out can link to an address. Others
/// open an application.
pub fn linkable(address: &str) -> bool {
    let scheme = address.split_once(':').map_or("", |(scheme, _)| scheme);
    let http = scheme.eq_ignore_ascii_case("http") || scheme.eq_ignore_ascii_case("https");
    http && !address.chars().any(|c| c < ' ' || c == '\u{7f}')
}

#[test]
fn an_address_is_on_this_computer_and_exact() {
    let found = local("https://127.0.0.1:8443/a/saml2?app=1", true).unwrap();
    assert_eq!(found.origin, "https://127.0.0.1:8443");
    assert_eq!(found.target, "/a/saml2?app=1");
    assert!(local("http://[::1]:80/", false).is_some());
    for wrong in [
        "https://127.0.0.1:8443/a?app=1",
        "https://127.0.0.1:8443",
        "https://127.0.0.1/",
        "https://localhost:1/",
        "https://10.0.0.1:1/",
        "https://127.0.0.1:01/",
        "https://a@127.0.0.1:1/",
        "https://127.0.0.1:1/a//b",
        "https://127.0.0.1:1/../b",
        "https://127.0.0.1:1/%41",
        "https://127.0.0.1:1/#a",
        "ftp://127.0.0.1:1/",
    ] {
        assert_eq!(local(wrong, false), None, "{wrong}");
    }
    assert_eq!(local("https://127.0.0.1:1/?code=1", true), None);
}
