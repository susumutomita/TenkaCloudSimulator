//! encoding/xml uses local element names, ignores attributes and text between
//! fields, and merges repeated Filter and Expiration elements into one rule.
use super::{Reply, Rule, xml};
use roxmltree::{Document, Node};

fn text(node: Node<'_, '_>) -> String {
    node.children()
        .filter(|n| n.is_text())
        .filter_map(|n| n.text())
        .collect()
}

fn parse_rule(node: Node<'_, '_>) -> Option<Rule> {
    let mut rule = Rule::default();
    for child in node.children().filter(Node::is_element) {
        match child.tag_name().name() {
            "ID" => rule.id = text(child),
            "Status" => rule.status = text(child),
            "Prefix" => rule.prefix = Some(text(child)),
            "Filter" => {
                let filter = rule.filter.get_or_insert_default();
                for element in child.children().filter(Node::is_element) {
                    match element.tag_name().name() {
                        "Prefix" => filter.prefix = Some(text(element)),
                        other => {
                            filter.other.get_or_insert_with(|| other.into());
                        }
                    }
                }
            }
            "Expiration" => {
                let expiration = rule.expiration.get_or_insert_default();
                for element in child.children().filter(Node::is_element) {
                    match element.tag_name().name() {
                        "Days" => {
                            let raw = text(element);
                            expiration.days = if raw.is_empty() {
                                0
                            } else {
                                raw.trim().parse().ok()?
                            };
                        }
                        other => {
                            expiration.other.get_or_insert_with(|| other.into());
                        }
                    }
                }
            }
            other => {
                rule.other.get_or_insert_with(|| other.into());
            }
        }
    }
    Some(rule)
}

pub(super) fn parse(body: &[u8]) -> Option<Vec<Rule>> {
    let source = std::str::from_utf8(body).ok()?;
    let source = xml::content(source.trim_start_matches('\u{feff}'))?;
    // Decode scans for the first element. After that element only whitespace
    // character data is accepted, even a trailing comment is invalid.
    let wrapped = format!("<input>{source}</input>");
    let doc = Document::parse(&wrapped).ok()?;
    let root = doc.root_element().first_element_child()?;
    if root.tag_name().name() != "LifecycleConfiguration"
        || root
            .next_siblings()
            .skip(1)
            .any(|n| !n.is_text() || !n.text().unwrap_or_default().trim().is_empty())
    {
        return None;
    }
    root.children()
        .filter(Node::is_element)
        .map(|node| {
            if node.tag_name().name() != "Rule" {
                return None;
            }
            parse_rule(node)
        })
        .collect()
}

fn prefix(out: &mut String, value: &Option<String>) {
    if let Some(text) = value {
        out.push_str(&format!("<Prefix>{}</Prefix>", xml::escape(text)))
    }
}

pub(super) fn render(entries: &[Rule]) -> Reply {
    let mut body = format!(
        "{}<LifecycleConfiguration xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\">",
        xml::HEADER
    );
    for rule in entries {
        body.push_str(&format!("<Rule><ID>{}</ID>", xml::escape(&rule.id)));
        if let Some(filter) = &rule.filter {
            body.push_str("<Filter>");
            prefix(&mut body, &filter.prefix);
            body.push_str("</Filter>");
        }
        prefix(&mut body, &rule.prefix);
        body.push_str(&format!("<Status>{}</Status>", xml::escape(&rule.status)));
        if let Some(expiration) = &rule.expiration {
            body.push_str(&format!(
                "<Expiration><Days>{}</Days></Expiration>",
                expiration.days
            ));
        }
        body.push_str("</Rule>");
    }
    body.push_str("</LifecycleConfiguration>");
    xml::xml(200, body)
}
