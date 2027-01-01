//! Names of synthetic users and the allowed mappings between their properties
//! and SAML fields. No caller gives claim names or values.

/// Which properties the assertion takes from the directory.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Mapping {
    pub object_id_as_subject: bool,
    pub upn_as_email: bool,
    pub upn_as_name: bool,
}

/// A canonical version 4 UUID in lower case.
pub fn canonical(id: &str) -> bool {
    id.len() == 36
        && id.bytes().enumerate().all(|(i, b)| match i {
            8 | 13 | 18 | 23 => b == b'-',
            14 => b == b'4',
            19 => matches!(b, b'8' | b'9' | b'a' | b'b'),
            _ => matches!(b, b'0'..=b'9' | b'a'..=b'f'),
        })
}

/// The same directory-bound address for Graph and SAML. `.invalid` never
/// denotes a delivery destination.
pub fn synthetic_email(tenant: &str, object: &str) -> Option<String> {
    (canonical(tenant) && canonical(object))
        .then(|| format!("user-{object}@{}", synthetic_domain(tenant)))
}

/// Names the directory by the last group of its canonical UUID. Amazon Cognito
/// accepts at most 40 characters as an identifier of an identity provider, and
/// applications register the domains of their users there.
pub fn synthetic_domain(tenant: &str) -> String {
    format!("tenant-{}.entra.invalid", &tenant[tenant.len() - 12..])
}
