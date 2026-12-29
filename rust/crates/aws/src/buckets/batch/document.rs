//! The Delete grammar rejects duplicate members, DTDs and extra documents.
//! Validate its shape before reporting unsupported conditions or invalid keys.
use super::{Failure, Object, rules};
use roxmltree::{Document, Node};
use rules::{Record, malformed};

pub(super) const NS: &str = "http://s3.amazonaws.com/doc/2006-03-01/";

use super::super::xml::content;

fn elements<'a, 'input>(parent: Node<'a, 'input>) -> impl Iterator<Item = Node<'a, 'input>> {
    parent.children().filter(|n| {
        !(n.is_comment() || n.is_text() && n.text().unwrap_or_default().trim().is_empty())
    })
}

fn member<'a, 'input>(node: Node<'a, 'input>) -> Option<&'a str> {
    // Namespace declarations are attributes in Go. roxmltree exposes only
    // effective namespace bindings, so inspect this particular opening tag.
    let source = node.document().input_text();
    if !node.is_element() || source[node.range()].split_once('>')?.0.contains('=') {
        return None;
    }
    Some(node.tag_name().name())
}

fn scalar(node: Node<'_, '_>) -> Option<String> {
    let mut out = String::new();
    for child in node.children().filter(|n| !n.is_comment()) {
        if !child.is_text() {
            return None;
        }
        let text = child.text()?;
        if out.len() + text.len() > rules::MAX_TEXT {
            return None;
        }
        out.push_str(text);
    }
    Some(out)
}

fn record(node: Node<'_, '_>) -> Option<Record> {
    let mut record = Record::default();
    for field in elements(node) {
        let value = scalar(field)?;
        match member(field)? {
            "Key" if record.key.is_none() => record.key = Some(value),
            "VersionId" if record.version.is_none() => record.version = Some(value),
            "ETag" if !record.etag => record.etag = true,
            "LastModifiedTime" if !record.modified => record.modified = true,
            "Size" if !record.size => record.size = true,
            _ => return None,
        }
    }
    Some(record)
}

fn decode(input: &[u8]) -> Option<(Vec<Record>, String)> {
    let body = content(std::str::from_utf8(input).ok()?)?;
    // A wrapper enforces the same rules for character data before and after
    // Delete, and rejects even empty DOCTYPE declarations.
    let source = format!("<input>{body}</input>");
    let doc = Document::parse(&source).ok()?;
    let mut roots = elements(doc.root_element());
    let root = roots.next()?;
    if roots.next().is_some()
        || !root.is_element()
        || root.tag_name().name() != "Delete"
        || !matches!(root.tag_name().namespace(), None | Some("") | Some(NS))
        || root.attributes().len() != 0
        || root.namespaces().any(|ns| ns.name().is_some())
    {
        return None;
    }
    let mut quiet = None;
    let mut objects = Vec::new();
    for field in elements(root) {
        match member(field)? {
            "Quiet" if quiet.is_none() => quiet = Some(scalar(field)?),
            "Object" if objects.len() < rules::MAX_RECORDS => objects.push(record(field)?),
            _ => return None,
        }
    }
    Some((objects, quiet.unwrap_or_default()))
}

pub(super) fn parse(body: &[u8]) -> Result<(Vec<Object>, bool), Failure> {
    let (records, quiet) = decode(body).ok_or_else(malformed)?;
    rules::validate(records, &quiet)
}
