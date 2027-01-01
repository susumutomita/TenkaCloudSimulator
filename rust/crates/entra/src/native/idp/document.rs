//! The XML documents that leave this identity provider. They have few
//! elements, no namespaces but the four below and no text that is not known,
//! so that their canonical form needs no general XML library.
use super::secret::{base64, digest};
use crate::{Certified, signing::Unavailable};

pub const PROTOCOL: &str = "urn:oasis:names:tc:SAML:2.0:protocol";
pub const ASSERTION: &str = "urn:oasis:names:tc:SAML:2.0:assertion";
pub const SIGNATURE: &str = "http://www.w3.org/2000/09/xmldsig#";
pub const RSA_SHA256: &str = "http://www.w3.org/2001/04/xmldsig-more#rsa-sha256";
const EXCLUSIVE: &str = "http://www.w3.org/2001/10/xml-exc-c14n#";
const ENVELOPED: &str = "http://www.w3.org/2000/09/xmldsig#enveloped-signature";
const SHA256: &str = "http://www.w3.org/2001/04/xmlenc#sha256";

fn namespace(prefix: &str) -> &'static str {
    match prefix {
        "samlp" => PROTOCOL,
        "saml" => ASSERTION,
        "ds" => SIGNATURE,
        "xs" => "http://www.w3.org/2001/XMLSchema",
        _ => unreachable!("an element without a known prefix"),
    }
}

/// One element with a prefix in its name. Its attributes have none, except for
/// declarations of namespaces.
#[derive(Clone, Debug)]
pub struct Element {
    name: &'static str,
    attributes: Vec<(&'static str, String)>,
    text: String,
    children: Vec<Element>,
}

impl Element {
    pub fn new(name: &'static str) -> Self {
        Self {
            name,
            attributes: Vec::new(),
            text: String::new(),
            children: Vec::new(),
        }
    }

    pub fn with(mut self, name: &'static str, value: impl Into<String>) -> Self {
        self.attributes.push((name, value.into()));
        self
    }

    /// Adds an attribute only if it has a value.
    pub fn with_some(self, name: &'static str, value: &str) -> Self {
        if value.is_empty() {
            self
        } else {
            self.with(name, value)
        }
    }

    pub fn declaring(self, name: &'static str) -> Self {
        let prefix = name.strip_prefix("xmlns:").unwrap_or_default();
        self.with(name, namespace(prefix))
    }

    pub fn containing(mut self, text: impl Into<String>) -> Self {
        self.text = text.into();
        self
    }

    pub fn holding(mut self, child: Self) -> Self {
        self.children.push(child);
        self
    }

    /// The document as it is sent.
    pub fn serialized(&self) -> String {
        let mut out = String::new();
        self.write(&mut out);
        out
    }

    fn write(&self, out: &mut String) {
        *out += "<";
        *out += self.name;
        for (name, value) in &self.attributes {
            attribute(out, name, |out| escape(out, value, Place::Document));
        }
        if self.text.is_empty() && self.children.is_empty() {
            *out += "/>";
            return;
        }
        *out += ">";
        escape(out, &self.text, Place::Document);
        for child in &self.children {
            child.write(out);
        }
        *out += "</";
        *out += self.name;
        *out += ">";
    }

    /// Exclusive XML canonicalization without comments.
    /// <https://www.w3.org/TR/xml-exc-c14n/>
    fn canonical(&self) -> String {
        let mut out = String::new();
        self.write_canonical(&mut out, &mut Vec::new());
        out
    }

    fn write_canonical(&self, out: &mut String, declared: &mut Vec<&'static str>) {
        let prefix = self.name.split(':').next().unwrap_or_default();
        *out += "<";
        *out += self.name;
        let known = declared.len();
        if !declared.contains(&prefix) {
            declared.push(prefix);
            let name = format!("xmlns:{prefix}");
            attribute(out, &name, |out| *out += namespace(prefix));
        }
        let mut attributes: Vec<_> = self.attributes.iter().collect();
        attributes.retain(|(name, _)| !name.starts_with("xmlns:"));
        attributes.sort_by_key(|(name, _)| *name);
        for (name, value) in attributes {
            attribute(out, name, |out| escape(out, value, Place::CanonicalValue));
        }
        *out += ">";
        escape(out, &self.text, Place::CanonicalText);
        for child in &self.children {
            child.write_canonical(out, declared);
        }
        *out += "</";
        *out += self.name;
        *out += ">";
        declared.truncate(known);
    }

    /// Signs this element and puts the signature after the issuer, where the
    /// SAML schema wants it.
    pub fn signed(mut self, signing: &Certified) -> Result<Self, Unavailable> {
        let signature = signature(&self, signing)?;
        self.children.insert(1, signature);
        Ok(self)
    }
}

fn attribute(out: &mut String, name: &str, value: impl FnOnce(&mut String)) {
    *out += " ";
    *out += name;
    *out += "=\"";
    value(out);
    *out += "\"";
}

/// An enveloped signature over an element that has an ID.
/// <https://www.w3.org/TR/xmldsig-core1/>
fn signature(element: &Element, signing: &Certified) -> Result<Element, Unavailable> {
    let method = |name, algorithm| Element::new(name).with("Algorithm", algorithm);
    let id = element.attributes.iter().find(|(name, _)| *name == "ID");
    let reference = id.map_or(String::new(), |(_, id)| format!("#{id}"));
    let value = base64(&digest(element.canonical()));
    let info = Element::new("ds:SignedInfo")
        .holding(method("ds:CanonicalizationMethod", EXCLUSIVE))
        .holding(method("ds:SignatureMethod", RSA_SHA256))
        .holding(
            Element::new("ds:Reference")
                .with("URI", reference)
                .holding(
                    Element::new("ds:Transforms")
                        .holding(method("ds:Transform", ENVELOPED))
                        .holding(method("ds:Transform", EXCLUSIVE)),
                )
                .holding(method("ds:DigestMethod", SHA256))
                .holding(Element::new("ds:DigestValue").containing(value)),
        );
    let signed = signing.signer.sign(info.canonical().as_bytes())?;
    let certificate = Element::new("ds:X509Certificate").containing(base64(&signing.certificate));
    Ok(Element::new("ds:Signature")
        .declaring("xmlns:ds")
        .holding(info)
        .holding(Element::new("ds:SignatureValue").containing(base64(&signed)))
        .holding(
            Element::new("ds:KeyInfo").holding(Element::new("ds:X509Data").holding(certificate)),
        ))
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Place {
    Document,
    CanonicalText,
    CanonicalValue,
}

fn escape(out: &mut String, text: &str, place: Place) {
    for letter in text.chars() {
        let escaped = match (letter, place) {
            ('&', _) => "&amp;",
            ('<', _) => "&lt;",
            ('>', Place::Document | Place::CanonicalText) => "&gt;",
            ('\'', Place::Document) => "&apos;",
            ('"', Place::Document | Place::CanonicalValue) => "&quot;",
            ('\t', Place::CanonicalValue) => "&#x9;",
            ('\n', Place::CanonicalValue) => "&#xA;",
            ('\r', Place::CanonicalText | Place::CanonicalValue) => "&#xD;",
            ('\t' | '\n' | '\r' | ' '..='\u{fffd}' | '\u{10000}'.., _) => {
                out.push(letter);
                continue;
            }
            _ => "\u{fffd}",
        };
        *out += escaped;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_signed_form_differs_from_the_sent_one() {
        let text = "a&<>\"'\t\r\u{1}é";
        let inner = Element::new("saml:Issuer")
            .with("b", text)
            .with("a", "")
            .containing(text);
        let outer = Element::new("samlp:Response")
            .declaring("xmlns:xs")
            .declaring("xmlns:saml")
            .declaring("xmlns:samlp")
            .holding(inner)
            .holding(Element::new("saml:Subject"));
        let assertion = format!("xmlns:saml=\"{ASSERTION}\"");
        assert_eq!(
            outer.serialized(),
            format!(
                "<samlp:Response xmlns:xs=\"http://www.w3.org/2001/XMLSchema\" {assertion} \
                 xmlns:samlp=\"{PROTOCOL}\">\
                 <saml:Issuer b=\"a&amp;&lt;&gt;&quot;&apos;\t\r\u{fffd}é\" a=\"\">\
                 a&amp;&lt;&gt;&quot;&apos;\t\r\u{fffd}é</saml:Issuer><saml:Subject/></samlp:Response>"
            )
        );
        assert_eq!(
            outer.canonical(),
            format!(
                "<samlp:Response xmlns:samlp=\"{PROTOCOL}\">\
                 <saml:Issuer {assertion} a=\"\" b=\"a&amp;&lt;>&quot;'&#x9;&#xD;\u{fffd}é\">\
                 a&amp;&lt;&gt;\"'\t&#xD;\u{fffd}é</saml:Issuer>\
                 <saml:Subject {assertion}></saml:Subject></samlp:Response>"
            )
        );
    }
}
