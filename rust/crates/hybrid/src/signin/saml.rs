//! The SAML messages of the service provider: its signed requests, and the checks of
//! the answers. <https://docs.oasis-open.org/security/saml/v2.0/>
use super::{
    address::{LONGEST, printable},
    metadata::Provider,
    random,
    xml::{ASSERTION, PROTOCOL, inner, is, moment, one, signed, text},
};
use crate::{clock, form::escape};
use anyhow::{Context, Result, bail, ensure};
use base64::{Engine, engine::general_purpose::STANDARD};
use flate2::{Compression, write::DeflateEncoder};
use openssl::{
    hash::MessageDigest,
    pkey::{PKeyRef, Private},
    sign::Signer,
};
use roxmltree::{Document, Node, ParsingOptions};
use std::{
    collections::{BTreeMap, BTreeSet},
    io::Write,
    time::Duration,
};
use time::{OffsetDateTime, macros::format_description};

const LARGEST: usize = 192 << 10;
const RSA_SHA256: &str = "http://www.w3.org/2001/04/xmldsig-more#rsa-sha256";
const SUCCESS: &str = "urn:oasis:names:tc:SAML:2.0:status:Success";
const PERSISTENT: &str = "urn:oasis:names:tc:SAML:2.0:nameid-format:persistent";
const BEARER: &str = "urn:oasis:names:tc:SAML:2.0:cm:bearer";
/// How old a message can be, and how far ahead the clock of its sender.
const AGE: Duration = Duration::from_secs(90);
const SKEW: Duration = Duration::from_secs(180);
const LASTING: Duration = Duration::from_secs(300);

/// One user pool as a service provider.
pub struct ServiceProvider<'a> {
    pub entity_id: String,
    /// The origin of the sign-in and the domain of the pool.
    pub root: String,
    pub key: &'a PKeyRef<Private>,
}

/// The user that an assertion names, and the format and qualifiers of the name.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct NameId {
    pub value: String,
    pub format: String,
    pub qualifier: String,
    pub sp_qualifier: String,
}

#[derive(Debug)]
pub struct Assertion {
    pub name: NameId,
    /// The values of each attribute. Nothing stands for one that is not a plain value.
    pub attributes: BTreeMap<String, Vec<Option<String>>>,
    pub session: String,
    pub session_end: Option<OffsetDateTime>,
}

fn xml(text: &str) -> String {
    let text = text.replace('&', "&amp;").replace('<', "&lt;");
    let text = text.replace('>', "&gt;").replace('\'', "&apos;");
    text.replace('"', "&quot;")
}

fn stamp(at: OffsetDateTime) -> String {
    const FORM: &[time::format_description::BorrowedFormatItem<'_>] =
        format_description!("[year]-[month]-[day]T[hour]:[minute]:[second].[subsecond digits:3]Z");
    at.format(FORM).unwrap_or_default()
}

impl ServiceProvider<'_> {
    pub fn acs(&self) -> String {
        format!("{}/{}", self.root, super::service::ACS)
    }

    fn logout_acs(&self) -> String {
        format!("{}/{}", self.root, super::service::LOGOUT_ACS)
    }

    fn head(&self, kind: &str, id: &str, to: &str) -> String {
        format!(
            "<samlp:{kind} xmlns:saml=\"{ASSERTION}\" xmlns:samlp=\"{PROTOCOL}\" ID=\"{id}\" \
             Version=\"2.0\" IssueInstant=\"{}\" Destination=\"{}\"",
            stamp(clock::now()),
            xml(to)
        )
    }

    fn issuer(&self) -> String {
        format!(
            "<saml:Issuer Format=\"urn:oasis:names:tc:SAML:2.0:nameid-format:entity\">{}</saml:Issuer>",
            xml(&self.entity_id)
        )
    }

    /// Asks for a sign-in. It returns the ID of the request and where the browser goes.
    pub fn sign_in(&self, provider: &Provider, relay: &str) -> Result<(String, String)> {
        let id = identifier()?;
        let request = format!(
            "{} AssertionConsumerServiceURL=\"{}\" \
             ProtocolBinding=\"urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST\">{}\
             <samlp:NameIDPolicy Format=\"{PERSISTENT}\" AllowCreate=\"true\"/></samlp:AuthnRequest>",
            self.head("AuthnRequest", &id, &provider.sign_in),
            xml(&self.acs()),
            self.issuer(),
        );
        Ok((id, self.redirect(&provider.sign_in, &request, relay)?))
    }

    /// Asks for the end of a session.
    pub fn sign_out(
        &self,
        provider: &Provider,
        name: &NameId,
        session: &str,
        relay: &str,
    ) -> Result<(String, String)> {
        let id = identifier()?;
        let mut attributes = String::new();
        for (attribute, value) in [
            ("NameQualifier", &name.qualifier),
            ("SPNameQualifier", &name.sp_qualifier),
            ("Format", &name.format),
        ] {
            if !value.is_empty() {
                attributes += &format!(" {attribute}=\"{}\"", xml(value));
            }
        }
        let request = format!(
            "{}>{}<saml:NameID{attributes}>{}</saml:NameID>\
             <samlp:SessionIndex xmlns:samlp=\"{PROTOCOL}\">{}</samlp:SessionIndex></samlp:LogoutRequest>",
            self.head("LogoutRequest", &id, &provider.sign_out),
            self.issuer(),
            xml(&name.value),
            xml(session),
        );
        Ok((id, self.redirect(&provider.sign_out, &request, relay)?))
    }

    /// The HTTP-Redirect binding, whose signature covers the query as it is sent.
    fn redirect(&self, to: &str, request: &str, relay: &str) -> Result<String> {
        let mut packed = DeflateEncoder::new(Vec::new(), Compression::best());
        packed.write_all(request.as_bytes())?;
        let query = format!(
            "SAMLRequest={}&RelayState={}&SigAlg={}",
            escape(&STANDARD.encode(packed.finish()?)),
            escape(relay),
            escape(RSA_SHA256)
        );
        let mut signer = Signer::new(MessageDigest::sha256(), self.key)?;
        let signature = signer.sign_oneshot_to_vec(query.as_bytes())?;
        let signature = escape(&STANDARD.encode(signature));
        Ok(format!("{to}?{query}&Signature={signature}"))
    }

    /// Reads the one signed assertion that answers a request.
    pub fn assertion(&self, provider: &Provider, request: &str, raw: &[u8]) -> Result<Assertion> {
        ensure!(raw.len() <= LARGEST, "a large response");
        let raw = std::str::from_utf8(raw)?;
        let document = parsed(raw)?;
        guard(&document)?;
        ensure!(provider.current(), "the metadata have expired");
        let response = document.root_element();
        let whole = signed(response, &provider.certificate)?;
        answer(response, provider, request, &self.acs(), whole)?;
        let assertion = one(response, ASSERTION, "Assertion")?.context("no assertion")?;
        ensure!(
            signed(assertion, &provider.certificate)? || whole,
            "an unsigned assertion"
        );
        let now = clock::now();
        let member = |node, name| one(node, ASSERTION, name)?.with_context(|| format!("no {name}"));
        let issued = time(assertion, "IssueInstant")?.context("no time")?;
        ensure!(
            assertion.attribute("Version") == Some("2.0")
                && printable(assertion.attribute("ID").unwrap_or_default(), LONGEST)
                && text(member(assertion, "Issuer")?) == provider.entity_id
                && issued <= now
                && now - issued <= AGE,
            "another assertion"
        );
        self.conditions(member(assertion, "Conditions")?, now)?;
        let subject = member(assertion, "Subject")?;
        self.confirmed(subject, request, now)?;
        let statement = member(assertion, "AuthnStatement")?;
        let signed_in = time(statement, "AuthnInstant")?.context("no time")?;
        ensure!(signed_in <= now, "a sign-in in the future");
        let name = member(subject, "NameID")?;
        let stated = |name_: &str| name.attribute(name_).unwrap_or_default().to_owned();
        Ok(Assertion {
            name: NameId {
                value: text(name),
                format: stated("Format"),
                qualifier: stated("NameQualifier"),
                sp_qualifier: stated("SPNameQualifier"),
            },
            attributes: attributes(assertion),
            session: statement
                .attribute("SessionIndex")
                .unwrap_or_default()
                .into(),
            session_end: time(statement, "SessionNotOnOrAfter")?,
        })
    }

    fn conditions(&self, conditions: Node<'_, '_>, now: OffsetDateTime) -> Result<()> {
        let from = time(conditions, "NotBefore")?.context("no start")?;
        let end = time(conditions, "NotOnOrAfter")?.context("no end")?;
        ensure!(
            from <= now && now < end && end <= now + LASTING,
            "another time"
        );
        let mut restrictions = 0;
        for condition in conditions.children().filter(Node::is_element) {
            if is(condition, ASSERTION, "AudienceRestriction") {
                restrictions += 1;
                ensure!(
                    inner(condition, ASSERTION, "Audience").any(|a| text(a) == self.entity_id),
                    "another audience"
                );
            } else if !is(condition, ASSERTION, "OneTimeUse") {
                bail!("an unknown condition");
            }
        }
        ensure!(restrictions != 0, "no audience");
        Ok(())
    }

    fn confirmed(&self, subject: Node<'_, '_>, request: &str, now: OffsetDateTime) -> Result<()> {
        let found = one(subject, ASSERTION, "SubjectConfirmation")?.context("no confirmation")?;
        let data = one(found, ASSERTION, "SubjectConfirmationData")?.context("no data")?;
        ensure!(
            one(subject, ASSERTION, "BaseID")?.is_none()
                && found.attribute("Method") == Some(BEARER)
                && one(found, ASSERTION, "NameID")?.is_none()
                && data.attribute("InResponseTo") == Some(request)
                && data.attribute("Recipient") == Some(&self.acs())
                && time(data, "NotBefore")?.is_none_or(|from| from <= now)
                && time(data, "NotOnOrAfter")?.is_some_and(|end| now < end),
            "another confirmation"
        );
        Ok(())
    }

    /// Checks that the provider has ended the whole session.
    pub fn signed_out(&self, provider: &Provider, request: &str, raw: &[u8]) -> Result<()> {
        let document = parsed(std::str::from_utf8(raw)?)?;
        let response = document.root_element();
        ensure!(is(response, PROTOCOL, "LogoutResponse"), "another message");
        ensure!(provider.current(), "the metadata have expired");
        ensure!(
            signed(response, &provider.certificate)?,
            "an unsigned answer"
        );
        answer(response, provider, request, &self.logout_acs(), true)?;
        let issued = time(response, "IssueInstant")?.context("no time")?;
        let code = one(response, PROTOCOL, "Status")?
            .and_then(|status| inner(status, PROTOCOL, "StatusCode").next());
        ensure!(
            issued <= clock::now()
                && one(response, ASSERTION, "Issuer")?.is_some()
                && printable(response.attribute("ID").unwrap_or_default(), 256)
                && code.is_some_and(|code| inner(code, PROTOCOL, "StatusCode").next().is_none()),
            "not a full sign-out"
        );
        Ok(())
    }
}

fn identifier() -> Result<String> {
    let mut raw = [0; 20];
    openssl::rand::rand_bytes(&mut raw)?;
    Ok(format!("id-{}", crate::sign::hex(&raw)))
}

fn parsed(raw: &str) -> Result<Document<'_>> {
    let options = ParsingOptions {
        allow_dtd: false,
        nodes_limit: 32 << 10,
    };
    Ok(Document::parse_with_options(raw, options)?)
}

fn time(node: Node<'_, '_>, name: &str) -> Result<Option<OffsetDateTime>> {
    let stated = node.attribute(name).filter(|text| !text.is_empty());
    stated
        .map(|text| moment(text).context("a wrong time"))
        .transpose()
}

/// What every answer states. Only a signed one has to name where it was sent.
fn answer(
    response: Node<'_, '_>,
    provider: &Provider,
    request: &str,
    to: &str,
    signed: bool,
) -> Result<()> {
    let now = clock::now();
    let destination = response.attribute("Destination").unwrap_or_default();
    let issued = time(response, "IssueInstant")?.context("no time")?;
    let issuer = one(response, ASSERTION, "Issuer")?;
    let status = one(response, PROTOCOL, "Status")?.context("no status")?;
    let code = one(status, PROTOCOL, "StatusCode")?.context("no status")?;
    ensure!(
        response.attribute("Version") == Some("2.0")
            && (destination == to || destination.is_empty() && !signed)
            && response.attribute("InResponseTo") == Some(request)
            && issued - SKEW <= now
            && now - issued <= AGE
            && issuer.is_none_or(|issuer| text(issuer) == provider.entity_id)
            && code.attribute("Value") == Some(SUCCESS),
        "another answer"
    );
    Ok(())
}

/// Refuses a response with more than one assertion, with encrypted parts or with
/// identifiers that two readers could understand in two ways.
fn guard(document: &Document<'_>) -> Result<()> {
    let root = document.root_element();
    ensure!(is(root, PROTOCOL, "Response"), "another message");
    let mut ids = BTreeSet::new();
    let (mut elements, mut assertions, mut responses) = (0, 0, 0);
    for node in document.descendants().filter(Node::is_element) {
        elements += 1;
        let depth = node.ancestors().take(34).filter(Node::is_element).count();
        ensure!(depth <= 32 && elements <= 4096, "a large response");
        match node.tag_name().name() {
            "Assertion" => {
                assertions += 1;
                ensure!(
                    is(node, ASSERTION, "Assertion") && depth == 2,
                    "a hidden assertion"
                );
            }
            "Response" => responses += 1,
            "EncryptedAssertion" | "EncryptedID" | "EncryptedAttribute" => bail!("encrypted"),
            _ => {}
        }
        for attribute in node.attributes() {
            if attribute.name().eq_ignore_ascii_case("id") {
                ensure!(
                    !attribute.value().is_empty() && ids.insert(attribute.value()),
                    "a repeated ID"
                );
            }
            ensure!(
                attribute.name() != "Algorithm"
                    || !attribute.value().to_lowercase().contains("sha1"),
                "SHA-1"
            );
        }
    }
    ensure!(assertions == 1 && responses == 1, "more than one assertion");
    let assertion = one(root, ASSERTION, "Assertion")?.context("no assertion")?;
    let subject = one(assertion, ASSERTION, "Subject")?.context("no subject")?;
    let name = one(subject, ASSERTION, "NameID")?.context("no name")?;
    let plain = name.attributes().all(|attribute| {
        attribute.namespace().is_none()
            && ["Format", "NameQualifier", "SPNameQualifier"].contains(&attribute.name())
            && printable(attribute.value(), LONGEST)
    });
    ensure!(
        plain && name.children().all(|c| c.is_text()),
        "an unclear name"
    );
    Ok(())
}

fn attributes(assertion: Node<'_, '_>) -> BTreeMap<String, Vec<Option<String>>> {
    let mut found: BTreeMap<String, Vec<Option<String>>> = BTreeMap::new();
    let mut unclear = BTreeSet::new();
    for statement in inner(assertion, ASSERTION, "AttributeStatement") {
        for attribute in inner(statement, ASSERTION, "Attribute") {
            let names: Vec<_> = attribute
                .attributes()
                .filter(|a| a.name() == "Name")
                .collect();
            let name = attribute.attribute("Name").unwrap_or_default();
            let plain = attribute
                .children()
                .filter(Node::is_element)
                .all(plain_value);
            if !plain || names.len() > 1 || names.iter().any(|a| a.namespace().is_some()) {
                unclear.extend(names.iter().map(|a| a.value().to_owned()));
            }
            let values = inner(attribute, ASSERTION, "AttributeValue");
            let values = values.map(|value| Some(text(value)));
            found.entry(name.into()).or_default().extend(values);
        }
    }
    for name in unclear {
        found.entry(name).or_default().fill(None);
    }
    found
}

/// Whether a value is one text, whose type says nothing else.
fn plain_value(value: Node<'_, '_>) -> bool {
    const INSTANCE: &str = "http://www.w3.org/2001/XMLSchema-instance";
    is(value, ASSERTION, "AttributeValue")
        && value.children().all(|child| child.is_text())
        && value.attributes().all(|attribute| {
            let (prefix, name) = match attribute.value().split_once(':') {
                Some((prefix, name)) => (Some(prefix), name),
                None => (None, attribute.value()),
            };
            let space = match prefix {
                Some(prefix) => value.lookup_namespace_uri(Some(prefix)),
                None => value.default_namespace(),
            };
            attribute.namespace() == Some(INSTANCE)
                && attribute.name() == "type"
                && matches!(name, "string" | "boolean")
                && space == Some("http://www.w3.org/2001/XMLSchema")
        })
}

/// A key for the requests, with the certificate that the operator gives to the
/// identity provider.
pub fn signer() -> Result<(openssl::pkey::PKey<Private>, openssl::x509::X509)> {
    use openssl::{
        asn1::Asn1Time,
        bn::BigNum,
        pkey::PKey,
        rsa::Rsa,
        x509::{X509Builder, X509NameBuilder, extension::KeyUsage},
    };
    let key = PKey::from_rsa(Rsa::generate(2048)?)?;
    let mut name = X509NameBuilder::new()?;
    name.append_entry_by_text("CN", "Local simulator SAML signing")?;
    let name = name.build();
    let mut serial = [0; 16];
    openssl::rand::rand_bytes(&mut serial)?;
    serial[0] = serial[0] & 0x7f | 1;
    let now = clock::now().unix_timestamp();
    let mut made = X509Builder::new()?;
    made.set_version(2)?;
    let serial = BigNum::from_slice(&serial)?.to_asn1_integer()?;
    made.set_serial_number(&serial)?;
    made.set_subject_name(&name)?;
    made.set_issuer_name(&name)?;
    made.set_not_before(&*Asn1Time::from_unix(now - 60)?)?;
    made.set_not_after(&*Asn1Time::from_unix(now + 24 * 3600)?)?;
    made.set_pubkey(&key)?;
    let usage = KeyUsage::new().critical().digital_signature().build()?;
    made.append_extension(usage)?;
    made.sign(&key, MessageDigest::sha256())?;
    Ok((key, made.build()))
}

/// A new relay state.
pub fn relay() -> Result<String> {
    random()
}
