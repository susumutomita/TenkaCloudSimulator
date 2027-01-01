//! The part of XML that SAML needs: names, times, exclusive canonicalization and
//! enveloped signatures. Everything that a caller reads is in the element whose
//! signature was checked, so nothing unsigned can take its place.
use crate::clock;
use anyhow::{Context, Result, bail};
use openssl::{base64, hash::MessageDigest, pkey::Id, sha, sign::Verifier, x509::X509};
use roxmltree::Node;
use std::{collections::BTreeSet, fmt::Write};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub const PROTOCOL: &str = "urn:oasis:names:tc:SAML:2.0:protocol";
pub const ASSERTION: &str = "urn:oasis:names:tc:SAML:2.0:assertion";
pub const METADATA: &str = "urn:oasis:names:tc:SAML:2.0:metadata";
pub const DSIG: &str = "http://www.w3.org/2000/09/xmldsig#";
const EXCLUSIVE: &str = "http://www.w3.org/2001/10/xml-exc-c14n#";
const ENVELOPED: &str = "http://www.w3.org/2000/09/xmldsig#enveloped-signature";
const XML: &str = "http://www.w3.org/XML/1998/namespace";

pub fn is(node: Node<'_, '_>, space: &str, name: &str) -> bool {
    node.is_element()
        && node.tag_name().name() == name
        && node.tag_name().namespace() == Some(space)
}

pub fn inner<'a, 'i>(
    node: Node<'a, 'i>,
    space: &'a str,
    name: &'a str,
) -> impl Iterator<Item = Node<'a, 'i>> {
    node.children().filter(move |child| is(*child, space, name))
}

/// The only child with this name. Two of them are an error, and none is not.
pub fn one<'a, 'i>(node: Node<'a, 'i>, space: &str, name: &str) -> Result<Option<Node<'a, 'i>>> {
    let mut found = node.children().filter(|child| is(*child, space, name));
    let first = found.next();
    if found.next().is_some() {
        bail!("a repeated element");
    }
    Ok(first)
}

/// The text of an element without what is in its children.
pub fn text(node: Node<'_, '_>) -> String {
    let parts = node.children().filter(|child| child.is_text());
    parts.filter_map(|part| part.text()).collect()
}

pub fn moment(text: &str) -> Option<OffsetDateTime> {
    OffsetDateTime::parse(text, &Rfc3339).ok()
}

/// The prefix that a name has in the document.
fn prefix(source: &str) -> &str {
    let end = source
        .find(|c: char| c.is_whitespace() || matches!(c, '/' | '>' | '='))
        .unwrap_or(source.len());
    source[..end]
        .split_once(':')
        .map_or("", |(prefix, _)| prefix)
}

#[derive(Clone, Copy)]
struct Rules<'a> {
    /// Prefixes that count as used everywhere.
    inclusive: &'a BTreeSet<&'a str>,
    comments: bool,
    /// The signature, which does not sign itself.
    without: Option<roxmltree::NodeId>,
}

/// <https://www.w3.org/TR/xml-exc-c14n/>
fn canonical(
    node: Node<'_, '_>,
    rules: Rules<'_>,
    known: &mut Vec<(String, String)>,
    out: &mut String,
) -> Result<()> {
    if Some(node.id()) == rules.without {
        return Ok(());
    }
    if node.is_text() {
        escape(out, node.text().unwrap_or_default(), false);
        return Ok(());
    }
    if node.is_comment() {
        if rules.comments {
            write!(out, "<!--{}-->", node.text().unwrap_or_default())?;
        }
        return Ok(());
    }
    if let Some(instruction) = node.pi() {
        let value = instruction.value.map_or(String::new(), |v| format!(" {v}"));
        write!(out, "<?{}{value}?>", instruction.target)?;
        return Ok(());
    }
    let source = node.document().input_text();
    let own = prefix(&source[node.range().start + 1..]);
    let name = node.tag_name().name();
    let qualified = |prefix: &str, name: &str| match prefix {
        "" => name.to_owned(),
        prefix => format!("{prefix}:{name}"),
    };
    let mut used: BTreeSet<&str> = rules.inclusive.clone();
    used.insert(own);
    let mut attributes = Vec::new();
    for attribute in node.attributes() {
        let space = attribute.namespace().unwrap_or_default();
        let short = prefix(&source[attribute.range_qname()]);
        if !short.is_empty() && space != XML {
            used.insert(short);
        }
        let written = qualified(short, attribute.name());
        attributes.push((space, attribute.name(), written, attribute.value()));
    }
    attributes.sort();
    let element = qualified(own, name);
    write!(out, "<{element}")?;
    let before = known.len();
    for short in used {
        let found = if short.is_empty() {
            node.default_namespace()
        } else {
            node.lookup_namespace_uri(Some(short))
        };
        let last = known.iter().rev().find(|(known, _)| known == short);
        let last = last.map_or("", |(_, space)| space.as_str());
        let space = found.unwrap_or_default();
        if space == last || space.is_empty() && !short.is_empty() {
            continue;
        }
        let name = qualified(if short.is_empty() { "" } else { "xmlns" }, short);
        let name = if name.is_empty() { "xmlns" } else { &name };
        write!(out, " {name}=\"")?;
        escape(out, space, true);
        out.push('"');
        known.push((short.into(), space.into()));
    }
    for (_, _, name, value) in attributes {
        write!(out, " {name}=\"")?;
        escape(out, value, true);
        out.push('"');
    }
    out.push('>');
    for child in node.children() {
        canonical(child, rules, known, out)?;
    }
    write!(out, "</{element}>")?;
    known.truncate(before);
    Ok(())
}

fn escape(out: &mut String, text: &str, value: bool) {
    for letter in text.chars() {
        match letter {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' if !value => out.push_str("&gt;"),
            '"' if value => out.push_str("&quot;"),
            '\t' if value => out.push_str("&#x9;"),
            '\n' if value => out.push_str("&#xA;"),
            '\r' => out.push_str("&#xD;"),
            letter => out.push(letter),
        }
    }
}

/// The prefixes and the choice about comments that an algorithm states.
fn method<'a>(node: Node<'a, '_>) -> Option<(BTreeSet<&'a str>, bool)> {
    let algorithm = node.attribute("Algorithm")?;
    let comments = match algorithm.strip_prefix(EXCLUSIVE)? {
        "" => false,
        "WithComments" => true,
        _ => return None,
    };
    let listed = node
        .children()
        .find(|child| is(*child, EXCLUSIVE, "InclusiveNamespaces"))
        .and_then(|list| list.attribute("PrefixList"));
    let prefixes = listed.unwrap_or_default().split_ascii_whitespace();
    let prefixes = prefixes.map(|p| if p == "#default" { "" } else { p });
    Some((prefixes.collect(), comments))
}

fn bytes(node: Node<'_, '_>) -> Result<Vec<u8>> {
    let text: String = text(node).split_ascii_whitespace().collect();
    Ok(base64::decode_block(&text)?)
}

fn hash(algorithm: &str, data: &[u8]) -> Option<Vec<u8>> {
    Some(match algorithm {
        "http://www.w3.org/2001/04/xmlenc#sha256" => sha::sha256(data).to_vec(),
        "http://www.w3.org/2001/04/xmldsig-more#sha384" => sha::sha384(data).to_vec(),
        "http://www.w3.org/2001/04/xmlenc#sha512" => sha::sha512(data).to_vec(),
        _ => return None,
    })
}

/// Checks the signature of an element with the one key that is trusted. An element
/// without a signature gives false. A wrong one is an error.
pub fn signed(element: Node<'_, '_>, trusted: &X509) -> Result<bool> {
    let Some(signature) = one(element, DSIG, "Signature")? else {
        return Ok(false);
    };
    let child = |node, name| one(node, DSIG, name)?.with_context(|| format!("no {name}"));
    if let Some(info) = one(signature, DSIG, "KeyInfo")? {
        let mut named = info
            .descendants()
            .filter(|n| is(*n, DSIG, "X509Certificate"));
        if let Some(named) = named.next()
            && bytes(named)? != trusted.to_der()?
        {
            bail!("another certificate");
        }
    }
    let now = openssl::asn1::Asn1Time::from_unix(clock::now().unix_timestamp())?;
    if trusted.not_before() > now || trusted.not_after() < now {
        bail!("the certificate is not valid now");
    }
    let signed_info = child(signature, "SignedInfo")?;
    let (inclusive, comments) =
        method(child(signed_info, "CanonicalizationMethod")?).context("unknown form")?;
    let mut content = String::new();
    let rules = Rules {
        inclusive: &inclusive,
        comments,
        without: None,
    };
    canonical(signed_info, rules, &mut Vec::new(), &mut content)?;
    let algorithm = child(signed_info, "SignatureMethod")?.attribute("Algorithm");
    let kind = algorithm.and_then(|a| a.strip_prefix("http://www.w3.org/2001/04/xmldsig-more#"));
    let (kind, digest) = match kind {
        Some("rsa-sha256") => (Id::RSA, MessageDigest::sha256()),
        Some("rsa-sha384") => (Id::RSA, MessageDigest::sha384()),
        Some("rsa-sha512") => (Id::RSA, MessageDigest::sha512()),
        Some("ecdsa-sha256") => (Id::EC, MessageDigest::sha256()),
        Some("ecdsa-sha384") => (Id::EC, MessageDigest::sha384()),
        Some("ecdsa-sha512") => (Id::EC, MessageDigest::sha512()),
        _ => bail!("an unknown signature method"),
    };
    let key = trusted.public_key()?;
    if key.id() != kind {
        bail!("a key of another kind");
    }
    let value = bytes(child(signature, "SignatureValue")?)?;
    if !Verifier::new(digest, &key)?.verify_oneshot(&value, content.as_bytes())? {
        bail!("a wrong signature");
    }
    let here = format!("#{}", element.attribute("ID").unwrap_or_default());
    let reference = inner(signed_info, DSIG, "Reference")
        .find(|r| {
            matches!(r.attribute("URI"), None | Some("")) || r.attribute("URI") == Some(&here)
        })
        .context("no reference to the element")?;
    let (mut enveloped, mut form) = (false, None);
    for transform in inner(child(reference, "Transforms")?, DSIG, "Transform") {
        if transform.attribute("Algorithm") == Some(ENVELOPED) {
            enveloped = true;
        } else {
            form = Some(method(transform).context("unknown transform")?);
        }
    }
    let (inclusive, comments) = form.context("no canonical form")?;
    if !enveloped {
        bail!("a signature that signs itself");
    }
    let rules = Rules {
        inclusive: &inclusive,
        comments,
        without: Some(signature.id()),
    };
    let mut content = String::new();
    canonical(element, rules, &mut Vec::new(), &mut content)?;
    let algorithm = child(reference, "DigestMethod")?.attribute("Algorithm");
    let computed = hash(algorithm.unwrap_or_default(), content.as_bytes());
    if computed.context("an unknown digest")? != bytes(child(reference, "DigestValue")?)? {
        bail!("another content than the signed one");
    }
    Ok(true)
}

#[test]
fn the_exclusive_form_states_only_what_is_used() {
    let source = "<?xml version=\"1.0\"?><a:r xmlns:a=\"urn:a\" xmlns:b=\"urn:b\" xmlns=\"urn:d\">\
                  <a:x z=\"1\" b:y='2&#10;\"' c=\"&lt;>\"><!-- c --><p>&gt;&amp;<![CDATA[<]]></p><q xmlns=\"\"/></a:x></a:r>";
    let document = roxmltree::Document::parse(source).unwrap();
    let form = |inclusive: &[&str]| {
        let inclusive = inclusive.iter().copied().collect();
        let rules = Rules {
            inclusive: &inclusive,
            comments: false,
            without: None,
        };
        let node = document.root_element().first_element_child().unwrap();
        let mut out = String::new();
        canonical(node, rules, &mut Vec::new(), &mut out).unwrap();
        out
    };
    assert_eq!(
        form(&[]),
        "<a:x xmlns:a=\"urn:a\" xmlns:b=\"urn:b\" c=\"&lt;>\" z=\"1\" b:y=\"2&#xA;&quot;\">\
         <p xmlns=\"urn:d\">&gt;&amp;&lt;</p><q></q></a:x>"
    );
    assert!(form(&[""]).starts_with("<a:x xmlns=\"urn:d\" xmlns:a=\"urn:a\""));
    assert!(form(&[""]).ends_with("<p>&gt;&amp;&lt;</p><q xmlns=\"\"></q></a:x>"));
}
