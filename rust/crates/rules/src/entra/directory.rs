//! Limits, names and sign-in decisions of one directory.
use super::address;
use crate::policy::equal_fold;
use alloc::{string::String, vec::Vec};

/// Applications, and also claims policies.
pub const MAX_APPLICATIONS: usize = 64;
/// Access tokens that are valid at the same time.
pub const MAX_TOKENS: usize = 256;
pub const TOKEN_SECONDS: u64 = 600;
/// Certificates of one application that have not expired.
pub const MAX_CERTIFICATES: usize = 4;
/// Redirect URIs, and also identifiers, of one application.
pub const MAX_ADDRESSES: usize = 256;
pub const MAX_DEFINITION_BYTES: usize = 4096;
/// The global template for applications that are not in the gallery.
/// https://learn.microsoft.com/graph/api/applicationtemplate-instantiate
pub const TEMPLATE: &str = "8adf8e6e-67b2-4cf2-a259-e3dc5476c621";

/// A short text for people or a fixed value.
pub fn text(value: &str) -> bool {
    !value.trim().is_empty()
        && !value.contains(char::is_control)
        && value.chars().count() <= address::MAX_CHARACTERS
}

pub fn group_claims(value: &str) -> bool {
    [
        "None",
        "SecurityGroup",
        "DirectoryRole",
        "ApplicationGroup",
        "All",
    ]
    .contains(&value)
}

/// The sign-on members of an application and its service principal. An empty
/// text and version 0 stand for a value that is not set.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Settings {
    pub identifiers: Vec<String>,
    pub group_claims: String,
    pub token_version: u8,
    pub redirects: Vec<String>,
    pub home_page: String,
    pub login: String,
}

impl Settings {
    pub fn valid(&self) -> bool {
        let optional = |value: &str, valid: fn(&str) -> bool| value.is_empty() || valid(value);
        self.token_version <= 2
            && distinct(&self.identifiers, address::identifier)
            && distinct(&self.redirects, address::redirect)
            && optional(&self.group_claims, group_claims)
            && optional(&self.home_page, address::web)
            && optional(&self.login, address::web)
    }
}

/// Valid addresses without a repetition.
pub fn distinct(list: &[String], valid: fn(&str) -> bool) -> bool {
    list.len() <= MAX_ADDRESSES
        && list
            .iter()
            .enumerate()
            .all(|(i, item)| valid(item) && !list[..i].contains(item))
}

/// The service principal repeats the redirect URIs of its application, in any
/// order.
pub fn same_addresses(one: &[String], other: &[String]) -> bool {
    let sorted = |list: &[String]| {
        let mut list = list.to_vec();
        list.sort_unstable();
        list
    };
    sorted(one) == sorted(other)
}

/// The user signs in only to an application that is completely configured.
pub fn signs_in(saml: bool, assignment_required: bool, assigned: bool) -> bool {
    saml && assignment_required && assigned
}

/// A client manages enterprise applications. A registration that holds
/// credentials or Graph permissions stays with the operator.
pub fn client_may_delete(from_template: bool, credentials: bool, permissions: bool) -> bool {
    from_template && !credentials && !permissions
}

/// The period of a certificate in nanoseconds since 1970. Its end is not part
/// of it.
pub fn in_period(now: i128, start: i128, end: i128) -> bool {
    (start..end).contains(&now)
}

const SECOND: i128 = 1_000_000_000;
/// The caller computes the end from its own clock.
const CLOCK_SKEW: i128 = 300 * SECOND;

/// The start and the end of a new certificate in whole seconds, or `None` for
/// an end that is not in the future or later than `latest`.
pub fn period(now: i128, wanted: i128, latest: i128) -> Option<(i128, i128)> {
    let end = wanted.div_euclid(SECOND);
    (wanted <= latest + CLOCK_SKEW && end * SECOND > now).then_some((now.div_euclid(SECOND), end))
}

/// Why this directory creates no invitation.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Uninvited {
    Exists,
    VerifiedDomain,
    NoGuests,
}

/// `address` passed [`address::invited_domain`], and `member` is the address of
/// the only user.
pub fn invite(address: &str, member: &str) -> Uninvited {
    let domain = |address: &str| address.split_once('@').map(|(_, d)| d.to_ascii_lowercase());
    if equal_fold(address, member) {
        Uninvited::Exists
    } else if domain(address) == domain(member) {
        Uninvited::VerifiedDomain
    } else {
        Uninvited::NoGuests
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::borrow::ToOwned;

    #[test]
    fn periods_are_whole_seconds_with_tolerance() {
        let now = 1_000 * SECOND + 5;
        let latest = 2_000 * SECOND;
        assert_eq!(
            period(now, 1_001 * SECOND + 9, latest),
            Some((1_000, 1_001))
        );
        assert_eq!(period(now, 1_000 * SECOND + 9, latest), None);
        assert_eq!(
            period(now, latest + CLOCK_SKEW, latest),
            Some((1_000, 2_300))
        );
        assert_eq!(period(now, latest + CLOCK_SKEW + 1, latest), None);
        assert!(in_period(5, 5, 6) && !in_period(6, 5, 6) && !in_period(4, 5, 6));
    }

    #[test]
    fn invitations_name_only_the_member() {
        let member = "user-s@tenant.invalid";
        assert_eq!(
            invite("U\u{17f}ER-S@tenant.invalid", member),
            Uninvited::Exists
        );
        assert_eq!(
            invite("x@TENANT.invalid", member),
            Uninvited::VerifiedDomain
        );
        assert_eq!(
            invite("user-s@a.tenant.invalid", member),
            Uninvited::NoGuests
        );
    }

    #[test]
    fn settings_hold_what_a_request_can_store() {
        let urn = |names: &[&str]| names.iter().map(|n| (*n).to_owned()).collect::<Vec<_>>();
        let mut settings = Settings::default();
        assert!(settings.valid());
        settings.identifiers = urn(&["urn:a", "urn:a"]);
        assert!(!settings.valid());
        settings.identifiers = urn(&["urn:a", "urn:b"]);
        assert!(
            settings.valid() && same_addresses(&settings.identifiers, &urn(&["urn:b", "urn:a"]))
        );
        settings.token_version = 3;
        assert!(!settings.valid());
    }
}
