//! What a SAML identity provider states about itself: its issuer, its pages and its
//! signing key. No signature of the document is checked: the operator chose it.
use super::{
    address::{self, LONGEST, Local, printable},
    pools::{refusal, refuse},
    xml::{DSIG, METADATA, PROTOCOL, inner, is, moment},
};
use crate::clock;
use anyhow::{Result, anyhow, bail};
use openssl::{asn1::Asn1Time, nid::Nid, pkey::Id, x509::X509};
use roxmltree::{Document, Node, ParsingOptions};
use std::collections::BTreeSet;
use time::OffsetDateTime;

pub const LARGEST: usize = 32 << 10;
const LARGEST_CERTIFICATE: usize = 8 << 10;
const REDIRECT: &str = "urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect";
const POST: &str = "urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST";

/// An identity provider, as its metadata describe it.
#[derive(Clone)]
pub struct Provider {
    pub entity_id: String,
    pub sign_in: String,
    /// Empty if a sign-out does not reach it.
    pub sign_out: String,
    pub certificate: X509,
    pub expires: Option<OffsetDateTime>,
}

impl Provider {
    /// Whether the key and the metadata are valid now.
    pub fn current(&self) -> bool {
        let Ok(now) = Asn1Time::days_from_now(0) else {
            return false;
        };
        self.certificate.not_before() <= now
            && self.certificate.not_after() > now
            && self.expires.is_none_or(|end| clock::now() < end)
    }
}

/// Reads a document. `signs_out` asks for the page that ends a session, too.
pub fn read(document: &str, signs_out: bool) -> Result<Provider> {
    let wrong = || anyhow!("unusable metadata");
    if document.is_empty() || document.len() > LARGEST {
        bail!(wrong());
    }
    let options = ParsingOptions {
        allow_dtd: false,
        nodes_limit: 16 << 10,
    };
    let document = Document::parse_with_options(document, options)?;
    if !bounded(&document) {
        bail!(wrong());
    }
    let entity = document.root_element();
    let roles: Vec<_> = inner(entity, METADATA, "IDPSSODescriptor").collect();
    let [role] = roles[..] else { bail!(wrong()) };
    let protocols = role.attribute("protocolSupportEnumeration");
    if !is(entity, METADATA, "EntityDescriptor")
        || !protocols.is_some_and(|p| p.split_ascii_whitespace().any(|p| p == PROTOCOL))
    {
        bail!(wrong());
    }
    let sign_in = page(role, "SingleSignOnService").ok_or_else(wrong)?;
    let sign_out = if signs_out {
        page(role, "SingleLogoutService").ok_or_else(wrong)?
    } else {
        String::new()
    };
    let mut expires = None;
    for stated in [entity, role]
        .iter()
        .filter_map(|n| n.attribute("validUntil"))
    {
        let end = moment(stated).ok_or_else(wrong)?;
        if clock::now() >= end {
            bail!(wrong());
        }
        expires = Some(expires.map_or(end, |known: OffsetDateTime| known.min(end)));
    }
    Ok(Provider {
        entity_id: entity.attribute("entityID").unwrap_or_default().into(),
        sign_in,
        sign_out,
        certificate: pin(role).ok_or_else(wrong)?,
        expires,
    })
}

/// The one signing key of a role.
fn pin(role: Node<'_, '_>) -> Option<X509> {
    let mut signing = inner(role, METADATA, "KeyDescriptor")
        .filter(|key| key.attribute("use") != Some("encryption"));
    let key = signing.next().filter(|_| signing.next().is_none())?;
    if !matches!(key.attribute("use"), None | Some("" | "signing")) {
        return None;
    }
    let only = |node: Node<'_, '_>, name: &str| {
        let mut found = node.children().filter(|child| is(*child, DSIG, name));
        let first = found.next().map(|child| child.id());
        first.filter(|_| found.next().is_none())
    };
    let document = key.document();
    let info = document.get_node(only(key, "KeyInfo")?)?;
    let data = document.get_node(only(info, "X509Data")?)?;
    let certificate = document.get_node(only(data, "X509Certificate")?)?;
    let text: String = super::xml::text(certificate).split_whitespace().collect();
    let der = openssl::base64::decode_block(&text).ok()?;
    if der.len() > LARGEST_CERTIFICATE || openssl::base64::encode_block(&der) != text {
        return None;
    }
    let certificate = X509::from_der(&der).ok()?;
    (certificate.to_der().ok()? == der && usable(&certificate)).then_some(certificate)
}

fn usable(certificate: &X509) -> bool {
    let Ok(key) = certificate.public_key() else {
        return false;
    };
    let known = match key.id() {
        Id::RSA => key.rsa().is_ok_and(|rsa| {
            let (n, e) = (rsa.n(), rsa.e().to_dec_str());
            let e = e.ok().and_then(|e| e.parse::<u64>().ok()).unwrap_or(0);
            (2048..=4096).contains(&n.num_bits())
                && n.is_bit_set(0)
                && (3..=0x7fff_ffff).contains(&e)
                && e % 2 == 1
        }),
        Id::EC => key.ec_key().is_ok_and(|key| {
            let curve = key.group().curve_name();
            [Nid::X9_62_PRIME256V1, Nid::SECP384R1, Nid::SECP521R1]
                .iter()
                .any(|known| curve == Some(*known))
        }),
        _ => false,
    };
    known && signs(certificate)
}

/// A certificate without a stated use can sign.
fn signs(certificate: &X509) -> bool {
    let Ok(text) = certificate.to_text() else {
        return false;
    };
    let text = String::from_utf8_lossy(&text);
    text.split_once("X509v3 Key Usage:")
        .and_then(|(_, rest)| rest.lines().nth(1))
        .is_none_or(|uses| uses.contains("Digital Signature"))
}

/// The page with the redirect binding. One with the POST binding can be beside it at
/// the same origin. It is never used.
fn page(role: Node<'_, '_>, name: &str) -> Option<String> {
    let (mut origin, mut redirect, mut post) = (None, None, false);
    for endpoint in inner(role, METADATA, name) {
        let location = endpoint.attribute("Location").unwrap_or_default();
        let place = address::local(location, false)?;
        let response = endpoint.attribute("ResponseLocation").unwrap_or_default();
        if !response.is_empty() || origin.get_or_insert(place.origin.clone()) != &place.origin {
            return None;
        }
        match endpoint.attribute("Binding")? {
            REDIRECT if redirect.is_none() => redirect = Some(location.to_owned()),
            POST if !post => post = true,
            _ => return None,
        }
    }
    redirect
}

/// Refuses ambiguous attributes, instructions, repeated identifiers and SHA-1.
fn bounded(document: &Document<'_>) -> bool {
    const PLAIN: [&str; 7] = [
        "entityID",
        "validUntil",
        "protocolSupportEnumeration",
        "use",
        "Binding",
        "Location",
        "ResponseLocation",
    ];
    let mut ids = BTreeSet::new();
    let mut elements = 0;
    document.descendants().all(|node| {
        if !node.is_element() {
            return !node.is_pi();
        }
        elements += 1;
        let mut names = BTreeSet::new();
        let attributes = node.attributes().all(|attribute| {
            let name = attribute.name();
            names.insert(name)
                && !(PLAIN.contains(&name) && attribute.namespace().is_some())
                && !(name.eq_ignore_ascii_case("id")
                    && (attribute.value().is_empty() || !ids.insert(attribute.value())))
                && !(name == "Algorithm" && attribute.value().to_lowercase().contains("sha1"))
        });
        attributes
            && elements <= 4096
            && node.attributes().len() <= 32
            && node.ancestors().take(34).filter(Node::is_element).count() <= 32
            && !(is(node, DSIG, "X509Certificate") && node.children().any(|n| n.is_element()))
    })
}

/// A page of the provider. It posts its answers to this origin with a cookie that a
/// browser sends only within one site: HTTPS and the same host.
pub fn same_site(page: &str, host: std::net::IpAddr) -> Option<Local> {
    address::local(page, false).filter(|place| place.secure && place.host == host)
}

/// Checks what a sign-in needs from the metadata of a provider.
pub fn usable_now(document: &str, signs_out: bool, host: std::net::IpAddr) -> Result<Provider> {
    let unusable = || refusal(502, "The identity provider's metadata is not usable.");
    let provider = read(document, signs_out).map_err(|_| unusable())?;
    if !printable(&provider.entity_id, LONGEST) || !provider.current() {
        bail!(unusable());
    }
    let near = |page: &str| same_site(page, host).is_some();
    if !near(&provider.sign_in) || !provider.sign_out.is_empty() && !near(&provider.sign_out) {
        bail!(refuse(format!(
            "The identity provider's sign-in and sign-out pages must be HTTPS addresses of {host}."
        )));
    }
    Ok(provider)
}
