//! The signed requests of the one service provider that a fixture trusts.
use super::{
    AUTHN_REQUEST_LIFETIME,
    answer::{ENTITY, NameId, PERSISTENT, POST},
    document::{ASSERTION, PROTOCOL},
    moment::{self, Nanos, SECOND, span},
    redirect::LONGEST,
    xml::{Attribute, Name, Reader, Stop, Token, declares, stable},
};
use regex::Regex;
use std::sync::LazyLock;

/// How far the clock of the service provider can be ahead.
const AHEAD: Nanos = 3 * SECOND;
/// The longest way of a request from the service provider to this computer.
const DELAY: Nanos = 90 * SECOND;

/// An ID that an answer can repeat anywhere.
fn usable_id(id: &str) -> bool {
    static ID: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new("^[_A-Za-z][A-Za-z0-9_.:-]{0,127}$").expect("a constant pattern")
    });
    ID.is_match(id)
}

fn fresh(issued: Nanos, now: Nanos) -> bool {
    issued <= now + AHEAD && now <= issued + DELAY
}

/// What a sign-in keeps of its request.
#[derive(Clone)]
pub struct SignIn {
    pub id: String,
    pub relay: String,
    pub expires: Nanos,
}

/// What a request must name.
pub struct Expected<'a> {
    pub destination: &'a str,
    pub entity_id: &'a str,
    pub acs: &'a str,
}

/// Reads a boolean as it is found in requests. An empty one is false.
fn boolean(text: &str) -> Option<bool> {
    match text.trim() {
        "1" | "t" | "T" | "TRUE" | "true" | "True" => Some(true),
        "0" | "f" | "F" | "FALSE" | "false" | "False" => Some(false),
        _ => text.is_empty().then_some(false),
    }
}

/// The last value of an attribute, with any prefix.
fn last<'a>(attributes: &'a [Attribute], name: &str) -> Option<&'a str> {
    let mut found = attributes.iter().rev().filter(|a| a.name.local == name);
    found.next().map(|a| a.value.as_str())
}

fn all_booleans(attributes: &[Attribute], name: &str) -> bool {
    let mut found = attributes.iter().filter(|a| a.name.local == name);
    found.all(|a| boolean(&a.value).is_some())
}

/// Reads an AuthnRequest that asks for a persistent identifier by form and for
/// nothing else. Its signature is checked before.
pub fn sign_in(document: &[u8], expected: &Expected, now: Nanos) -> Option<SignIn> {
    if document.len() > LONGEST || !stable(document) {
        return None;
    }
    let mut reader = Reader::new(document);
    let attributes = loop {
        match reader.next().ok()? {
            Token::Start(name, attributes) if name == Name::new(PROTOCOL, "AuthnRequest") => {
                break attributes;
            }
            Token::Start(..) => return None,
            _ => {}
        }
    };
    let mut issuer = None;
    let mut policy: Option<[Option<String>; 2]> = None;
    loop {
        let (name, attributes) = match reader.next().ok()? {
            Token::Start(name, attributes) => (name, attributes),
            Token::End(_) => break,
            _ => continue,
        };
        match (name.space.as_str(), name.local.as_str()) {
            (ASSERTION, "Issuer") => issuer = Some(reader.text().ok()?),
            (PROTOCOL, "NameIDPolicy") => {
                let policy = policy.get_or_insert_default();
                for (known, name) in policy.iter_mut().zip(["Format", "SPNameQualifier"]) {
                    if let Some(value) = last(&attributes, name) {
                        *known = Some(value.into());
                    }
                }
                if !all_booleans(&attributes, "AllowCreate") {
                    return None;
                }
                reader.skip().ok()?;
            }
            // The detached signature is the only one, and the rest would need
            // a choice that this identity provider does not have.
            (_, "Signature")
            | (ASSERTION, "Subject" | "Conditions")
            | (PROTOCOL, "RequestedAuthnContext" | "Scoping") => return None,
            _ => reader.skip().ok()?,
        }
    }

    let value = |name| last(&attributes, name).unwrap_or_default();
    let [format, qualifier] = policy?;
    let id = value("ID");
    let times = attributes.iter().filter(|a| a.name.local == "IssueInstant");
    let mut issued = None;
    for time in times.filter(|a| !a.value.is_empty()) {
        issued = Some(moment::read(&time.value)?);
    }
    let issued = issued.filter(|_| !value("IssueInstant").is_empty())?;
    let asks_for_this = value("Destination") == expected.destination
        && value("Version") == "2.0"
        && issuer.as_deref() == Some(expected.entity_id)
        && value("AssertionConsumerServiceURL") == expected.acs
        && value("ProtocolBinding") == POST
        && value("AssertionConsumerServiceIndex").is_empty()
        && value("AttributeConsumingServiceIndex").is_empty()
        && all_booleans(&attributes, "ForceAuthn")
        && all_booleans(&attributes, "IsPassive")
        && boolean(value("IsPassive")) == Some(false)
        && format.as_deref() == Some(PERSISTENT)
        && qualifier.is_none_or(|q| q == expected.entity_id);
    (asks_for_this && usable_id(id) && fresh(issued, now)).then(|| SignIn {
        id: id.into(),
        relay: String::new(),
        expires: issued + span(AUTHN_REQUEST_LIFETIME),
    })
}

/// A request to end one session.
pub struct SignOut {
    pub id: String,
    pub issuer: String,
    pub name_id: NameId,
    pub session: String,
}

struct Part {
    attributes: Vec<Attribute>,
    text: String,
}

impl Part {
    fn value(&self, name: &str) -> String {
        let plain = |a: &&Attribute| a.name.space.is_empty() && a.name.local == name;
        let found = self.attributes.iter().find(plain);
        found.map_or(String::new(), |a| a.value.clone())
    }
}

/// Reads a LogoutRequest that has exactly the parts below, so that no other
/// subject, signature or session can hide in it.
pub fn sign_out(document: &[u8], destination: &str, now: Nanos) -> Option<SignOut> {
    if document.is_empty() || document.len() > LONGEST || !stable(document) {
        return None;
    }
    const ROOT: &[&str] = &[
        "ID",
        "Version",
        "IssueInstant",
        "NotOnOrAfter",
        "Destination",
    ];
    const NAME: &[&str] = &["Format", "NameQualifier", "SPNameQualifier"];
    let shape = [
        (PROTOCOL, "LogoutRequest", ROOT),
        (ASSERTION, "Issuer", &["Format"][..]),
        (ASSERTION, "NameID", NAME),
        (PROTOCOL, "SessionIndex", &[]),
    ];
    let mut reader = Reader::new(document);
    let mut parts: Vec<Part> = Vec::new();
    let mut depth = 0;
    loop {
        match reader.next() {
            Err(Stop::End) => break,
            Err(Stop::Invalid) => return None,
            Ok(Token::Start(name, attributes)) => {
                if depth > 1 || depth == 0 && !parts.is_empty() {
                    return None;
                }
                let (space, local, allowed) = shape.get(parts.len())?;
                let permitted = attributes.iter().enumerate().all(|(at, a)| {
                    let first = attributes[..at].iter().all(|b| b.name != a.name);
                    let plain = a.name.space.is_empty() && allowed.contains(&a.name.local.as_str());
                    first && (declares(&a.name) || plain)
                });
                if name != Name::new(space, local) || !permitted {
                    return None;
                }
                parts.push(Part {
                    attributes,
                    text: String::new(),
                });
                depth += 1;
            }
            Ok(Token::End(_)) => depth -= 1,
            Ok(Token::Text(text)) if depth == 2 => parts.last_mut()?.text += &text,
            Ok(Token::Text(text)) if text.trim().is_empty() => {}
            Ok(_) => return None,
        }
    }
    let [root, issuer, name, session] = <[Part; 4]>::try_from(parts).ok()?;
    let issued = moment::read(&root.value("IssueInstant"))?;
    let limit = root
        .attributes
        .iter()
        .find(|a| a.name == Name::new("", "NotOnOrAfter"));
    let limited = limit.is_none_or(|limit| {
        moment::read(&limit.value).is_some_and(|limit| issued < limit && now < limit)
    });
    let id = root.value("ID");
    let right = root.value("Version") == "2.0"
        && root.value("Destination") == destination
        && matches!(issuer.value("Format").as_str(), "" | ENTITY)
        && usable_id(&id)
        && fresh(issued, now)
        && limited;
    right.then(|| SignOut {
        id,
        issuer: issuer.text,
        name_id: NameId {
            value: name.text.clone(),
            format: name.value("Format"),
            qualifier: name.value("NameQualifier"),
            sp_qualifier: name.value("SPNameQualifier"),
        },
        session: session.text,
    })
}
