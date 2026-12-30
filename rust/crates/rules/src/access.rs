use crate::policy::ADMINISTRATOR;
use alloc::string::String;

pub const TTL_MS: i64 = 15 * 60 * 1000;
pub const LIMIT: usize = 1000;

fn valid_name(name: &str) -> bool {
    name.bytes()
        .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
}
pub fn operator_token(value: &str) -> bool {
    (32..=256).contains(&value.len()) && valid_name(value)
}
pub fn participant(name: &str) -> bool {
    (1..=64).contains(&name.len()) && name != ADMINISTRATOR && valid_name(name)
}
pub fn select(authenticated: &str, requested: &[u8], capabilities: bool) -> Option<String> {
    if operator(authenticated) && !requested.is_empty() {
        Some(String::from_utf8_lossy(requested).into_owned())
    } else if requested.is_empty() || requested == authenticated.as_bytes() || capabilities {
        Some(authenticated.into())
    } else {
        None
    }
}
pub fn expires(now: i64, parent: i64) -> i64 {
    parent.min(now.saturating_add(TTL_MS))
}
pub fn full(count: usize, replacing: bool) -> bool {
    count >= LIMIT && !replacing
}

pub fn operator(name: &str) -> bool {
    name == ADMINISTRATOR
}

pub fn queue_owner(selected: &str, scoped: bool) -> bool {
    operator(selected) && !scoped
}

pub fn issue_participant(authenticated: &str) -> Result<(), &'static str> {
    if operator(authenticated) {
        Ok(())
    } else {
        Err("Only the host may issue participant access")
    }
}

pub fn active(now: i64, expires: i64) -> bool {
    now < expires
}

pub fn browser_identity(name: String, parent: Option<&str>) -> Option<String> {
    (parent == Some(name.as_str())).then_some(name)
}

#[derive(Debug, PartialEq, Eq)]
pub enum Rejection {
    Host,
    Origin,
    EncodedPath,
    CrossSite,
}

pub struct Admission<'a> {
    pub remote: bool,
    pub hostname: &'a str,
    pub userinfo: bool,
    pub same_origin: bool,
    pub path: &'a str,
    pub decoded: &'a str,
    pub get: bool,
    pub query: bool,
    pub document_navigation: bool,
    pub cross_site: bool,
}

/// Development mode runs only the inner server's origin and site checks.
/// A present but malformed origin is distinct from an omitted header.
pub enum Origin<'a> {
    Missing,
    Invalid,
    Parsed { scheme: &'a str, authority: &'a str },
}

pub fn admit_development(
    host: &str,
    origin: Origin<'_>,
    cross_site: bool,
) -> Result<(), &'static str> {
    match origin {
        Origin::Missing => {}
        Origin::Parsed {
            scheme: "http" | "https",
            authority,
        } if authority == host => {}
        _ => return Err("Cross-origin requests are not allowed"),
    }
    if cross_site {
        return Err("Cross-site requests are not allowed");
    }
    Ok(())
}

pub fn admit(r: &Admission<'_>) -> Result<(), Rejection> {
    if r.userinfo
        || (r.hostname != "localhost"
            && !r
                .hostname
                .parse::<core::net::IpAddr>()
                .is_ok_and(|ip| r.remote || ip.to_canonical().is_loopback()))
    {
        return Err(Rejection::Host);
    }
    if !r.same_origin {
        return Err(Rejection::Origin);
    }
    if !r.path.starts_with("/_simulator/") && r.decoded.starts_with("/_simulator/") {
        return Err(Rejection::EncodedPath);
    }
    let navigation = r.get
        && matches!(r.decoded, "/_simulator/login" | "/_simulator/terminal")
        && !r.query
        && r.document_navigation;
    if r.cross_site && !navigation {
        return Err(Rejection::CrossSite);
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn issuing_checks_actor_but_queue_checks_selected_and_scope() {
        assert!(issue_participant(ADMINISTRATOR).is_ok());
        assert!(issue_participant("student").is_err());
        assert!(queue_owner(ADMINISTRATOR, false));
        assert!(!queue_owner("student", false));
        assert!(!queue_owner(ADMINISTRATOR, true));
        assert!(!active(42, 42));
        assert_eq!(browser_identity("student".into(), None), None);
        assert_eq!(browser_identity("student".into(), Some("other")), None);
        assert_eq!(
            browser_identity("student".into(), Some("student")).as_deref(),
            Some("student")
        );
    }

    #[test]
    fn admission_rejects_in_order_before_navigation_exception() {
        let mut r = Admission {
            remote: false,
            hostname: "example.com",
            userinfo: false,
            same_origin: false,
            path: "/%5Fsimulator/login",
            decoded: "/_simulator/login",
            get: true,
            query: false,
            document_navigation: true,
            cross_site: true,
        };
        assert_eq!(admit(&r), Err(Rejection::Host));
        r.remote = true;
        assert_eq!(admit(&r), Err(Rejection::Host));
        r.hostname = "192.0.2.1";
        assert_eq!(admit(&r), Err(Rejection::Origin));
        r.remote = false;
        assert_eq!(admit(&r), Err(Rejection::Host));
        r.hostname = "::1";
        assert_eq!(admit(&r), Err(Rejection::Origin));
        r.same_origin = true;
        assert_eq!(admit(&r), Err(Rejection::EncodedPath));
        r.path = r.decoded;
        assert_eq!(admit(&r), Ok(()));
        r.query = true;
        assert_eq!(admit(&r), Err(Rejection::CrossSite));
    }
}
