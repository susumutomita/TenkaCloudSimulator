//! The requests of the applications of a directory. Nothing proves who sent
//! them, and nothing after this treats them as signed.
//! <https://learn.microsoft.com/entra/identity/enterprise-apps/howto-enforce-signed-saml-authentication>
use super::{
    answer::{EMAIL_ADDRESS, ENTITY, PERSISTENT, TRANSIENT, UNSPECIFIED},
    document::{ASSERTION, PROTOCOL, SIGNATURE},
    moment,
    redirect::{has, inflate},
    secret::from_base64,
    web::{pairs, single},
    xml::{Attribute, Name, Reader, Stop, Token, declares},
};
use regex::Regex;
use std::sync::LazyLock;

const DEFLATE: &[u8] = b"urn:oasis:names:tc:SAML:2.0:bindings:URL-Encoding:DEFLATE";

/// Reads a query of the HTTP-Redirect binding: its document, and its relay
/// state if it has one.
pub fn redirected(query: &str) -> Option<(Vec<u8>, Option<String>)> {
    let parts = pairs(query.as_bytes())?;
    if has(&parts, "SAMLResponse")
        || has(&parts, "SAMLEncoding") && single(&parts, "SAMLEncoding") != Some(DEFLATE)
    {
        return None;
    }
    let relay = match single(&parts, "RelayState") {
        Some(relay) => Some(String::from_utf8(relay.to_vec()).ok()?),
        None if has(&parts, "RelayState") => return None,
        None => None,
    };
    // An HTML form cannot carry these characters unchanged.
    if relay.iter().flat_map(|r| r.chars()).any(char::is_control) {
        return None;
    }
    let packed = single(&parts, "SAMLRequest")?;
    if packed.iter().any(|b| matches!(b, b'\r' | b'\n')) {
        return None;
    }
    let (document, rest) = inflate(&from_base64(packed)?)?;
    (rest == 0).then_some((document, relay))
}

/// An element with all that is in it. A declaration of a namespace is an
/// attribute in the space `xmlns`, so that it is never mistaken for a value.
#[derive(Default)]
pub struct Element {
    name: Name,
    attributes: Vec<Attribute>,
    children: Vec<Element>,
    pub text: String,
}

fn space(c: char) -> bool {
    matches!(c, ' ' | '\t' | '\r' | '\n')
}

impl Element {
    pub fn attribute(&self, name: &str) -> Option<&str> {
        let plain = |a: &&Attribute| a.name.space.is_empty() && a.name.local == name;
        let found = self.attributes.iter().find(plain);
        found.map(|a| a.value.as_str())
    }

    /// A member by its local name. `read` has checked the namespaces, and that
    /// only a session index comes twice.
    pub fn child(&self, name: &str) -> Option<&Element> {
        self.children.iter().find(|child| child.name.local == name)
    }

    pub fn is_sign_out(&self) -> bool {
        self.name.local == "LogoutRequest"
    }

    /// An optional boolean. Without it the answer is no.
    fn flag(&self, name: &str) -> Option<bool> {
        match self.attribute(name).map(|text| text.trim_matches(space)) {
            Some("true" | "1") => Some(true),
            Some("false" | "0") | None => Some(false),
            Some(_) => None,
        }
    }

    /// An optional attribute that needs a value. Without it, it is empty here.
    fn nonempty(&self, name: &str) -> Option<String> {
        match self.attribute(name) {
            Some("") => None,
            value => Some(value.unwrap_or_default().into()),
        }
    }

    /// Tells whether an element has no other attributes than these.
    fn only(&self, allowed: &[&str]) -> bool {
        self.attributes.iter().all(|a| {
            declares(&a.name) || a.name.space.is_empty() && allowed.contains(&a.name.local.as_str())
        })
    }

    fn new(name: Name, attributes: Vec<Attribute>) -> Option<Self> {
        // A prefix without a declaration stays in the place of the namespace.
        // Every namespace in use has a colon, and a relative one is not one.
        let known = |name: &Name| name.space.is_empty() || name.space.contains(':');
        let first =
            |(at, a): (usize, &Attribute)| attributes[..at].iter().all(|b| b.name != a.name);
        (known(&name)
            && attributes
                .iter()
                .all(|a| a.name.space == "xmlns" || known(&a.name))
            && attributes.iter().enumerate().all(first))
        .then(|| Self {
            name,
            attributes,
            ..Self::default()
        })
    }
}

/// Reads one whole document without a document type.
fn document(text: &[u8]) -> Option<Element> {
    let text = text.strip_prefix(b"\xef\xbb\xbf").unwrap_or(text);
    let mut reader = Reader::new(text);
    let mut root = None;
    let mut open: Vec<Element> = Vec::new();
    loop {
        let start = reader.position();
        match reader.next() {
            Err(Stop::End) => return root,
            Err(Stop::Invalid) | Ok(Token::Directive(_)) => return None,
            Ok(Token::Comment) => {}
            Ok(Token::Instruction(target)) => {
                if target.eq_ignore_ascii_case("xml") && start != 0 {
                    return None;
                }
            }
            Ok(Token::Text(part)) => match open.last_mut() {
                Some(parent) => parent.text += &part,
                // Neither a reference nor a CDATA section can be out here.
                None if text[start..reader.position()]
                    .iter()
                    .all(|b| space((*b).into())) => {}
                None => return None,
            },
            Ok(Token::Start(name, attributes)) => {
                if open.is_empty() && root.is_some() {
                    return None;
                }
                open.push(Element::new(name, attributes)?);
            }
            Ok(Token::End(_)) => {
                let done = open.pop()?;
                match open.last_mut() {
                    Some(parent) => parent.children.push(done),
                    None => root = Some(done),
                }
            }
        }
    }
}

enum Content {
    /// Neither the content nor the attributes are looked at.
    Any,
    Nothing,
    Text,
}

type Member = (
    (&'static str, &'static str),
    Content,
    &'static [&'static str],
);

const ISSUER: Member = ((ASSERTION, "Issuer"), Content::Text, &["Format"]);
const SIGNED: Member = ((SIGNATURE, "Signature"), Content::Any, &[]);
const EXTENSIONS: Member = ((PROTOCOL, "Extensions"), Content::Any, &[]);

/// The permitted members of each message in the order of the SAML schema. Entra
/// refuses a Subject. A RequestedAuthnContext and a Scoping would need a choice
/// of methods and a proxy.
/// <https://learn.microsoft.com/entra/identity-platform/single-sign-on-saml-protocol>
/// <https://learn.microsoft.com/entra/identity-platform/single-sign-out-saml-protocol>
const SIGN_IN: &[Member] = &[
    ISSUER,
    SIGNED,
    EXTENSIONS,
    (
        (PROTOCOL, "NameIDPolicy"),
        Content::Nothing,
        &["Format", "SPNameQualifier", "AllowCreate"],
    ),
    ((ASSERTION, "Conditions"), Content::Any, &[]),
];
const SIGN_OUT: &[Member] = &[
    ISSUER,
    SIGNED,
    EXTENSIONS,
    (
        (ASSERTION, "NameID"),
        Content::Text,
        &["NameQualifier", "SPNameQualifier", "Format", "SPProvidedID"],
    ),
    ((PROTOCOL, "SessionIndex"), Content::Text, &[]),
];

fn permits((_, content, attributes): &Member, element: &Element) -> bool {
    let blank = element.text.trim_matches(space).is_empty();
    let right = match content {
        Content::Any => return true,
        Content::Nothing => blank,
        Content::Text => !blank,
    };
    right && element.only(attributes) && element.children.is_empty()
}

/// Tells whether a text is a time in UTC.
pub fn utc(text: &str) -> bool {
    static FORM: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?Z$")
            .expect("a constant pattern")
    });
    FORM.is_match(text) && moment::read(text).is_some() && !text.starts_with("0000")
}

/// Reads a sign-in or a sign-out. As in Entra, it can be old.
pub fn read(text: &[u8]) -> Option<Element> {
    /// An XML ID has no colon.
    static ID: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new("^[_A-Za-z][A-Za-z0-9_.-]{0,127}$").expect("a constant pattern")
    });
    let root = document(text)?;
    let mut members = match (root.name.space.as_str(), root.name.local.as_str()) {
        (PROTOCOL, "AuthnRequest") => SIGN_IN,
        (PROTOCOL, "LogoutRequest") => SIGN_OUT,
        _ => return None,
    };
    for child in &root.children {
        let here = |((space, local), ..): &Member| child.name == Name::new(space, local);
        let at = members.iter().position(here)?;
        if !permits(&members[at], child) {
            return None;
        }
        let repeats = child.name.local == "SessionIndex";
        members = &members[if repeats { at } else { at + 1 }..];
    }
    // The issuer is an application, which is an entity.
    let format = root.child("Issuer")?.attribute("Format");
    let right = root.text.trim_matches(space).is_empty()
        && format.is_none_or(|format| format == ENTITY)
        && root.attribute("Version") == Some("2.0")
        && root.attribute("ID").is_some_and(|id| ID.is_match(id))
        && root.attribute("IssueInstant").is_some_and(utc);
    right.then_some(root)
}

/// What a sign-in asks for. What it does not say is empty.
#[derive(Clone)]
pub struct Asked {
    pub id: String,
    pub entity_id: String,
    pub acs: String,
    /// The format and the qualifier of the identifier.
    pub format: String,
    pub qualifier: String,
}

impl Asked {
    /// Follows the request rules of Entra. What they ignore is not looked at.
    pub fn read(root: &Element) -> Option<Self> {
        // A passive sign-in needs a session, which does not exist here.
        if root.flag("IsPassive")? || root.flag("ForceAuthn").is_none() {
            return None;
        }
        let (mut format, mut qualifier) = (String::new(), String::new());
        if let Some(policy) = root.child("NameIDPolicy") {
            policy.flag("AllowCreate")?;
            format = policy.nonempty("Format")?;
            qualifier = policy.nonempty("SPNameQualifier")?;
        }
        let known = ["", PERSISTENT, UNSPECIFIED, EMAIL_ADDRESS, TRANSIENT];
        // The answer repeats the qualifier, and an XML attribute does not keep
        // these characters.
        if !known.contains(&format.as_str()) || qualifier.contains(['\t', '\r', '\n']) {
            return None;
        }
        Some(Self {
            id: root.attribute("ID")?.into(),
            entity_id: root.child("Issuer")?.text.clone(),
            acs: root.nonempty("AssertionConsumerServiceURL")?,
            format,
            qualifier,
        })
    }
}
