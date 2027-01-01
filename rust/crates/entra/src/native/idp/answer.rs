//! What the identity provider says: its metadata, a sign-in and a sign-out.
use super::{
    EMAIL_CLAIM, NAME_CLAIM, OBJECT_CLAIM, TENANT_CLAIM,
    document::Element,
    moment::{Nanos, SECOND, milliseconds, rounded},
    secret::{base64, hex, opaque, random},
};
use crate::{Certified, Host, signing::Unavailable};

pub const PERSISTENT: &str = "urn:oasis:names:tc:SAML:2.0:nameid-format:persistent";
pub const TRANSIENT: &str = "urn:oasis:names:tc:SAML:2.0:nameid-format:transient";
pub const UNSPECIFIED: &str = "urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified";
pub const EMAIL_ADDRESS: &str = "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress";
pub const ENTITY: &str = "urn:oasis:names:tc:SAML:2.0:nameid-format:entity";
pub const POST: &str = "urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST";
pub const REDIRECT: &str = "urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect";
const SUCCESS: &str = "urn:oasis:names:tc:SAML:2.0:status:Success";
const BEARER: &str = "urn:oasis:names:tc:SAML:2.0:cm:bearer";
const PASSWORD: &str = "urn:oasis:names:tc:SAML:2.0:ac:classes:unspecified";
const URI_NAME: &str = "urn:oasis:names:tc:SAML:2.0:attrname-format:uri";

/// How far the clock of the application can be behind.
const EARLIER: Nanos = 3 * SECOND;

/// Names the subject of an assertion. A later sign-out must repeat all of it.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct NameId {
    pub value: String,
    pub format: String,
    pub qualifier: String,
    pub sp_qualifier: String,
}

pub struct Assertion {
    pub issuer: String,
    pub audience: String,
    pub recipient: String,
    /// The ID of the request.
    pub request: String,
    pub now: Nanos,
    pub until: Nanos,
    /// The end of a session that can be signed out.
    pub session_until: Option<Nanos>,
    pub session: String,
    pub subject: NameId,
    pub tenant: String,
    pub object: String,
    pub email: String,
    /// No claim without a value.
    pub name: String,
}

impl Assertion {
    fn element(&self, host: &Host) -> Result<Element, String> {
        let (now, until) = (milliseconds(self.now), milliseconds(self.until));
        let text = |name, value: &str| Element::new(name).containing(value);
        let subject = Element::new("saml:Subject")
            .holding(
                text("saml:NameID", &self.subject.value)
                    .with_some("Format", &self.subject.format)
                    .with_some("NameQualifier", &self.subject.qualifier)
                    .with_some("SPNameQualifier", &self.subject.sp_qualifier),
            )
            .holding(
                Element::new("saml:SubjectConfirmation")
                    .with("Method", BEARER)
                    .holding(
                        Element::new("saml:SubjectConfirmationData")
                            .with("InResponseTo", &self.request)
                            .with("NotOnOrAfter", &until)
                            .with("Recipient", &self.recipient),
                    ),
            );
        let conditions = Element::new("saml:Conditions")
            .with("NotBefore", milliseconds(self.now - EARLIER))
            .with("NotOnOrAfter", until)
            .holding(
                Element::new("saml:AudienceRestriction")
                    .holding(text("saml:Audience", &self.audience)),
            );
        let authentication = Element::new("saml:AuthnStatement")
            .with("AuthnInstant", &now)
            .with("SessionIndex", &self.session)
            .with_some(
                "SessionNotOnOrAfter",
                &self.session_until.map(milliseconds).unwrap_or_default(),
            )
            .holding(
                Element::new("saml:AuthnContext")
                    .holding(text("saml:AuthnContextClassRef", PASSWORD)),
            );
        let claim = |name: &str, format, value: &str| {
            Element::new("saml:Attribute")
                .with("Name", name)
                .with_some("NameFormat", format)
                .holding(text("saml:AttributeValue", value))
        };
        let mut claims = Element::new("saml:AttributeStatement")
            .holding(claim(OBJECT_CLAIM, "", &self.object))
            .holding(claim(TENANT_CLAIM, "", &self.tenant))
            .holding(claim(EMAIL_CLAIM, URI_NAME, &self.email));
        if !self.name.is_empty() {
            claims = claims.holding(claim(NAME_CLAIM, URI_NAME, &self.name));
        }
        Ok(Element::new("saml:Assertion")
            .declaring("xmlns:saml")
            .with("ID", format!("_{}", opaque(host)?))
            .with("IssueInstant", now)
            .with("Version", "2.0")
            .holding(text("saml:Issuer", &self.issuer))
            .holding(subject)
            .holding(conditions)
            .holding(authentication)
            .holding(claims))
    }

    /// The response with the signed assertion in it, signed too, in base64.
    pub fn response(&self, signing: &Certified, host: &Host) -> Result<String, Unavailable> {
        let assertion = self.element(host).map_err(|_| Unavailable::Failed)?;
        let assertion = assertion.signed(signing)?;
        let head = Element::new("samlp:Response")
            .declaring("xmlns:saml")
            .declaring("xmlns:samlp")
            .declaring("xmlns:xs");
        answer(
            head,
            &self.issuer,
            &self.request,
            self.now,
            &self.recipient,
            host,
        )?
        .holding(assertion)
        .signed(signing)
        .map(|response| base64(response.serialized().as_bytes()))
    }
}

/// The signed answer to a sign-out, in base64.
pub fn signed_out(
    issuer: &str,
    request: &str,
    now: Nanos,
    destination: &str,
    signing: &Certified,
    host: &Host,
) -> Result<String, Unavailable> {
    let head = Element::new("samlp:LogoutResponse")
        .declaring("xmlns:saml")
        .declaring("xmlns:samlp");
    answer(head, issuer, request, now, destination, host)?
        .signed(signing)
        .map(|response| base64(response.serialized().as_bytes()))
}

fn answer(
    head: Element,
    issuer: &str,
    request: &str,
    now: Nanos,
    destination: &str,
    host: &Host,
) -> Result<Element, Unavailable> {
    let id = random::<20>(host).map_err(|_| Unavailable::Failed)?;
    Ok(head
        .with("ID", format!("id-{}", hex(&id)))
        .with("InResponseTo", request)
        .with("Version", "2.0")
        .with("IssueInstant", milliseconds(now))
        .with("Destination", destination)
        .holding(
            Element::new("saml:Issuer")
                .with("Format", ENTITY)
                .containing(issuer),
        )
        .holding(
            Element::new("samlp:Status")
                .holding(Element::new("samlp:StatusCode").with("Value", SUCCESS)),
        ))
}

pub struct Metadata<'a> {
    pub issuer: &'a str,
    pub until: Nanos,
    /// Requests must have a signature.
    pub signed_requests: bool,
    pub certificate: &'a [u8],
    pub sign_in: &'a str,
    /// Empty without a sign-out.
    pub sign_out: &'a str,
    pub formats: &'a [&'a str],
}

impl Metadata<'_> {
    /// Describes only what works here. Every value is an address on this
    /// computer, a constant or base64, and none needs an escape.
    pub fn document(&self) -> Vec<u8> {
        const METADATA: &str = "urn:oasis:names:tc:SAML:2.0:metadata";
        const KEY: &str = "http://www.w3.org/2000/09/xmldsig#";
        let endpoint = |name, location: &str| {
            format!("<{name} Binding=\"{REDIRECT}\" Location=\"{location}\"></{name}>")
        };
        let signed = if self.signed_requests {
            " WantAuthnRequestsSigned=\"true\""
        } else {
            ""
        };
        let sign_out = if self.sign_out.is_empty() {
            String::new()
        } else {
            endpoint("SingleLogoutService", self.sign_out)
        };
        let formats: String = self
            .formats
            .iter()
            .map(|format| format!("<NameIDFormat>{format}</NameIDFormat>"))
            .collect();
        format!(
            "<EntityDescriptor xmlns=\"{METADATA}\" validUntil=\"{until}\" entityID=\"{issuer}\">\
             <IDPSSODescriptor xmlns=\"{METADATA}\" \
             protocolSupportEnumeration=\"urn:oasis:names:tc:SAML:2.0:protocol\"{signed}>\
             <KeyDescriptor use=\"signing\"><KeyInfo xmlns=\"{KEY}\"><X509Data xmlns=\"{KEY}\">\
             <X509Certificate xmlns=\"{KEY}\">{certificate}</X509Certificate></X509Data></KeyInfo>\
             </KeyDescriptor>{sign_out}{formats}{sign_in}</IDPSSODescriptor></EntityDescriptor>",
            until = milliseconds(rounded(self.until)),
            issuer = self.issuer,
            certificate = base64(self.certificate),
            sign_in = endpoint("SingleSignOnService", self.sign_in),
        )
        .into_bytes()
    }
}
