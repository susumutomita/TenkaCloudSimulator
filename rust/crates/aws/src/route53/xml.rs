//! Validate tree shape before decoding scalar types. Reading through an
//! enclosing element lets us distinguish duplicate roots and outer text.
//! DTD loading stays disabled.
use super::*;
use roxmltree::{Document, Node};
use std::collections::BTreeSet;
const CREATE: &str = "CreateHostedZoneRequest";
const CHANGE: &str = "ChangeResourceRecordSetsRequest";
const PROCESSING: &str = "XML processing instructions are unsupported.";
const DIRECTIVE: &str = "XML directives are unsupported.";
const ROOT: &str = "Expected one operation-specific XML document.";
const MALFORMED: &str = "Malformed XML.";
const VALUE: &str = "Invalid XML field value.";

fn shape(node: Node<'_, '_>) -> Result<()> {
    let tag = node.tag_name().name();
    let fields: &[&str] = match tag {
        CREATE => &["Name", "CallerReference", "HostedZoneConfig"],
        "HostedZoneConfig" => &["Comment", "PrivateZone"],
        CHANGE => &["ChangeBatch"],
        "ChangeBatch" => &["Comment", "Changes"],
        "Changes" => &["Change"],
        "Change" => &["Action", "ResourceRecordSet"],
        "ResourceRecordSet" => &["Name", "Type", "TTL", "ResourceRecords"],
        "ResourceRecords" => &["ResourceRecord"],
        "ResourceRecord" => &["Value"],
        _ => {
            if matches!(tag, "TTL" | "PrivateZone") && text(node).trim().is_empty() {
                return Err(invalid("Empty typed XML field."));
            }
            if node.first_element_child().is_some() {
                return Err(invalid("Unexpected nested XML field."));
            }
            return Ok(());
        }
    };
    if !text(node).trim().is_empty() {
        return Err(invalid("Unexpected container text."));
    }
    let mut seen = BTreeSet::new();
    for child in node.children().filter(Node::is_element) {
        let name = child.tag_name().name();
        if !fields.contains(&name)
            || (!seen.insert(name) && !matches!(name, "Change" | "ResourceRecord"))
        {
            return Err(invalid(format!("Unknown or duplicate XML field: {name}")));
        }
        shape(child)?;
    }
    Ok(())
}

// encoding/xml checks quoted pseudo-attributes with no space around '='.
fn declaration<'a>(mut attrs: &'a str, prefix: &str) -> &'a str {
    while let Some((_, tail)) = attrs.split_once(prefix) {
        let Some(c) = tail.chars().next() else { break };
        attrs = &tail[c.len_utf8()..];
        if matches!(c, '\'' | '"') {
            return attrs.split_once(c).map_or("", |(v, _)| v);
        }
    }
    ""
}

fn decode<T>(bytes: &[u8], root: &str, read: impl FnOnce(Node<'_, '_>) -> Result<T>) -> Result<T> {
    let mut data = std::str::from_utf8(bytes)
        .map_err(|_| invalid(MALFORMED))?
        .trim_start();
    loop {
        // Go accepts comments between declarations until the first root.
        if let Some(comment) = data.strip_prefix("<!--") {
            let (_, tail) = comment.split_once("--").ok_or_else(|| invalid(MALFORMED))?;
            data = tail
                .strip_prefix('>')
                .ok_or_else(|| invalid(MALFORMED))?
                .trim_start();
            continue;
        }
        let Some(decl) = data
            .strip_prefix("<?xml")
            .filter(|s| s.starts_with(char::is_whitespace) || s.starts_with("?>"))
        else {
            break;
        };
        let (attrs, rest) = decl.split_once("?>").ok_or_else(|| invalid(MALFORMED))?;
        let encoding = declaration(attrs, "encoding=");
        if !matches!(declaration(attrs, "version="), "" | "1.0")
            || (!encoding.is_empty() && !encoding.eq_ignore_ascii_case("UTF-8"))
        {
            return Err(invalid(MALFORMED));
        }
        data = rest.trim_start();
    }
    if data.starts_with("<!") && !data.starts_with("<!--") && !data.starts_with("<![CDATA[") {
        return Err(invalid(if data.contains('>') {
            DIRECTIVE
        } else {
            MALFORMED
        }));
    }
    // Go reports top-level character data before any later declaration.
    if let Some((prefix, _)) = data.split_once('<')
        && !prefix.is_empty()
    {
        let text = format!("<input>{prefix}</input>");
        let fragment = Document::parse(&text).map_err(|_| invalid(MALFORMED))?;
        if !fragment
            .root_element()
            .text()
            .unwrap_or_default()
            .trim()
            .is_empty()
        {
            return Err(invalid("Unexpected XML text."));
        }
    }
    let wrapped = format!("<input>{data}</input>");
    let doc = Document::parse(&wrapped).map_err(|e| {
        invalid(match e {
            roxmltree::Error::UnknownNamespace(..) => "Unsupported XML namespace.",
            roxmltree::Error::DuplicatedAttribute(..) => "XML attributes are unsupported.",
            roxmltree::Error::DtdDetected => DIRECTIVE,
            _ if data.contains("<?xml") => PROCESSING,
            _ if data.contains("<!DOCTYPE") => DIRECTIVE,
            _ => MALFORMED,
        })
    })?;
    let wrapper = doc.root_element();
    let mut top = None;
    for n in wrapper.descendants().skip(1) {
        if n.is_pi() {
            return Err(invalid(PROCESSING));
        }
        if n.is_text()
            && n.parent() == Some(wrapper)
            && !n.text().unwrap_or_default().trim().is_empty()
        {
            return Err(invalid("Unexpected XML text."));
        }
        if !n.is_element() {
            continue;
        }
        if n.ancestors().take(15).count() > 14 {
            return Err(invalid("XML nesting exceeds limit."));
        }
        if !matches!(n.tag_name().namespace(), None | Some("") | Some(NAMESPACE)) {
            return Err(invalid("Unsupported XML namespace."));
        }
        if n.attributes().len() != 0 || n.namespaces().any(|ns| ns.name().is_some()) {
            return Err(invalid("XML attributes are unsupported."));
        }
        if n.parent() == Some(wrapper) && (top.replace(n).is_some() || n.tag_name().name() != root)
        {
            return Err(invalid(ROOT));
        }
    }
    let n = top.ok_or_else(|| invalid("XML body required."))?;
    shape(n)?;
    read(n)
}

fn text(node: Node<'_, '_>) -> String {
    node.children()
        .filter(Node::is_text)
        .filter_map(|n| n.text())
        .collect()
}
fn get<'a, 'd>(node: Option<Node<'a, 'd>>, tag: &str) -> Option<Node<'a, 'd>> {
    node?
        .children()
        .find(|n| n.is_element() && n.tag_name().name() == tag)
}
fn field(node: Option<Node<'_, '_>>, tag: &str) -> String {
    get(node, tag).map(text).unwrap_or_default()
}

pub(super) fn zone(data: &[u8]) -> Result<(String, String, String)> {
    decode(data, CREATE, |n| {
        let config = get(Some(n), "HostedZoneConfig");
        if let Some(zone) = get(config, "PrivateZone") {
            match text(zone).trim() {
                "1" | "t" | "T" | "true" | "True" | "TRUE" => {
                    return Err(invalid(
                        "Private zones and VPC associations are unsupported.",
                    ));
                }
                "0" | "f" | "F" | "false" | "False" | "FALSE" => {}
                _ => return Err(invalid(VALUE)),
            }
        }
        Ok((
            field(Some(n), "Name"),
            field(Some(n), "CallerReference"),
            field(config, "Comment"),
        ))
    })
}
pub(super) fn batch(data: &[u8]) -> Result<(String, Vec<Change>)> {
    decode(data, CHANGE, |n| {
        let batch = get(Some(n), "ChangeBatch");
        let mut changes = Vec::new();
        for change in get(batch, "Changes")
            .into_iter()
            .flat_map(|p| p.children())
            .filter(Node::is_element)
        {
            let record = get(Some(change), "ResourceRecordSet");
            let ttl = get(record, "TTL")
                .map(|v| text(v).trim().parse::<i64>().map_err(|_| invalid(VALUE)))
                .transpose()?;
            let values = get(record, "ResourceRecords")
                .into_iter()
                .flat_map(|p| p.children())
                .filter(Node::is_element)
                .filter_map(|r| get(Some(r), "Value"))
                .map(text)
                .collect();
            changes.push(Change {
                action: field(Some(change), "Action"),
                record: Record {
                    name: field(record, "Name"),
                    kind: field(record, "Type"),
                    ttl,
                    values,
                },
            });
        }
        Ok((field(batch, "Comment"), changes))
    })
}
