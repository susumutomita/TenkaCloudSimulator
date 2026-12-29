use super::{Failure, Reply, Tag, rules, xml};
use roxmltree::{Document, Node};

const NS: &str = "http://s3.amazonaws.com/doc/2006-03-01/";

fn elements<'a, 'input>(parent: Node<'a, 'input>) -> impl Iterator<Item = Node<'a, 'input>> {
    parent.children().filter(|n| {
        !(n.is_comment() || n.is_text() && n.text().unwrap_or_default().trim().is_empty())
    })
}

fn one<'a, 'input>(parent: Node<'a, 'input>) -> Option<Node<'a, 'input>> {
    let mut children = elements(parent);
    let child = children.next()?;
    children.next().is_none().then_some(child)
}

fn parse<T>(body: &[u8], name: &str, read: impl FnOnce(Node<'_, '_>) -> Option<T>) -> Option<T> {
    let input = xml::content(std::str::from_utf8(body).ok()?)?;
    let source = format!("<input>{input}</input>");
    let doc = Document::parse(&source).ok()?;
    let root = one(doc.root_element())?;
    if !root.is_element()
        || root.tag_name().name() != name
        || !matches!(root.tag_name().namespace(), None | Some("") | Some(NS))
        || root.attributes().len() != 0
        || root.namespaces().any(|n| n.name().is_some())
    {
        return None;
    }
    // Go counts xmlns declarations as attributes, even redundant declarations
    // that the XML tree exposes only as an inherited namespace.
    for node in root.descendants().skip(1) {
        if node.is_pi()
            || node.is_element() && source[node.range()].split_once('>')?.0.contains('=')
        {
            return None;
        }
    }
    read(root)
}

fn text(node: Node<'_, '_>) -> Option<String> {
    node.children()
        .filter(|n| !n.is_comment())
        .map(|n| n.is_text().then(|| n.text()).flatten())
        .collect()
}

pub(super) fn class(body: &[u8]) -> Result<&'static str, Failure> {
    let value = parse(body, "DefaultStorageClassConfiguration", |root| {
        let field = one(root)?;
        if !field.has_tag_name("DefaultStorageClass") {
            return None;
        }
        text(field)
    })
    .ok_or_else(|| {
        Failure::new(
            "MalformedXML",
            "Expected a DefaultStorageClassConfiguration with one DefaultStorageClass.",
        )
    })?;
    rules::class(value.trim())
}

fn tag(node: Node<'_, '_>) -> Option<Tag> {
    if !node.has_tag_name("Tag") {
        return None;
    }
    let mut key = None;
    let mut value = None;
    for field in elements(node) {
        match field.tag_name().name() {
            "Key" if key.is_none() => key = Some(text(field)?),
            "Value" if value.is_none() => value = Some(text(field)?),
            _ => return None,
        }
    }
    Some(Tag {
        key: key?,
        value: value?,
    })
}

pub(super) fn tags(body: &[u8]) -> Result<Vec<Tag>, Failure> {
    parse(body, "Tagging", |root| {
        let set = one(root)?;
        if !set.has_tag_name("TagSet") {
            return None;
        }
        elements(set).map(tag).collect()
    })
    .ok_or_else(|| {
        Failure::new(
            "MalformedXML",
            "Expected Tagging/TagSet/Tag with exactly one Key and Value.",
        )
    })
}

pub(super) fn configuration(class: &str) -> Reply {
    xml::xml(
        200,
        format!(
            "{}<DefaultStorageClassConfiguration xmlns=\"{NS}\"><DefaultStorageClass>{class}</DefaultStorageClass></DefaultStorageClassConfiguration>",
            xml::HEADER
        ),
    )
}

pub(super) fn tagging(tags: Vec<Tag>) -> Reply {
    let mut body = format!("{}<Tagging xmlns=\"{NS}\"><TagSet>", xml::HEADER);
    for tag in tags {
        body.push_str(&format!(
            "<Tag><Key>{}</Key><Value>{}</Value></Tag>",
            xml::escape(&tag.key),
            xml::escape(&tag.value)
        ));
    }
    body.push_str("</TagSet></Tagging>");
    xml::xml(200, body)
}
