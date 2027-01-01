//! The domain names of distributions. The emulator gives a distribution an address of
//! its own machine with a port. In AWS it has a name, and the Host header of its
//! viewers has no port.
use crate::{
    ports::Naming,
    stacks::{at, text_at, xml},
};
use roxmltree::Node;
use std::{collections::BTreeMap, net::SocketAddr, ops::Range};

/// Ends the domain name of every distribution.
pub const ZONE: &str = "cloudfront.net";

/// The ID of a distribution by the address that its viewers call.
pub type Distributions = BTreeMap<String, String>;

pub fn name(id: &str) -> String {
    format!("{}.{ZONE}", id.to_lowercase())
}

/// Whether a distribution has a domain name instead of an address.
pub fn named(address: &str) -> bool {
    address
        .strip_suffix(ZONE)
        .is_some_and(|rest| rest.ends_with('.'))
}

pub fn is_id(text: &str) -> bool {
    (1..=64).contains(&text.len())
        && text
            .bytes()
            .all(|b| b.is_ascii_uppercase() || b.is_ascii_digit())
}

/// Whether every origin of a distribution is a bucket, which is static content.
fn is_static(distribution: Node<'_, '_>) -> bool {
    let has = |node: Node<'_, '_>, name: &str| !at(node, name).is_empty();
    let origins: Vec<_> = distribution
        .descendants()
        .filter(|node| node.has_tag_name_local("Origin"))
        .collect();
    !origins.is_empty()
        && origins
            .iter()
            .all(|origin| has(*origin, "S3OriginConfig") && !has(*origin, "CustomOriginConfig"))
}

trait Local {
    fn has_tag_name_local(&self, name: &str) -> bool;
}

impl Local for Node<'_, '_> {
    /// Like encoding/xml, which does not look at the namespace.
    fn has_tag_name_local(&self, name: &str) -> bool {
        self.is_element() && self.tag_name().name() == name
    }
}

/// Puts the domain name of each distribution into an answer of the CloudFront API.
/// An answer that is not XML stays as it is.
pub fn in_answer(answer: Vec<u8>, naming: Naming) -> Vec<u8> {
    if naming == Naming::None {
        return answer;
    }
    let edits = xml(&answer, |root| {
        let found = root.descendants().filter(|node| {
            node.has_tag_name_local("Distribution")
                || node.has_tag_name_local("DistributionSummary")
        });
        let edit = |node: Node<'_, '_>| -> Option<(Range<usize>, String)> {
            let id = text_at(node, "Id");
            let address = at(node, "DomainName").into_iter().rfind(|name| {
                let text: String = name.children().filter_map(|child| child.text()).collect();
                text.parse::<SocketAddr>()
                    .is_ok_and(|address| address.ip().is_loopback())
            })?;
            let kept = naming == Naming::Dynamic && is_static(node);
            let text = address.first_child()?.range().start..address.last_child()?.range().end;
            (is_id(&id) && !kept).then(|| (text, name(&id)))
        };
        found.filter_map(edit).collect::<Vec<_>>()
    });
    let mut named = Vec::with_capacity(answer.len());
    let mut done = 0;
    for (range, name) in edits.unwrap_or_default() {
        named.extend_from_slice(&answer[done..range.start]);
        named.extend_from_slice(name.as_bytes());
        done = range.end;
    }
    named.extend_from_slice(&answer[done..]);
    named
}

/// The distributions of a whole answer to ListDistributions that are enabled. An
/// address is a domain name, as in AWS, if `naming` gives it one. Otherwise it is the
/// listener of the emulator, and only for static content.
pub fn bindings(list: &[u8], naming: Naming) -> Option<Distributions> {
    xml(list, |root| {
        let items = at(root, "Items>DistributionSummary");
        let quantity: usize = text_at(root, "Quantity").trim().parse().unwrap_or(0);
        let whole = root.has_tag_name_local("DistributionList")
            && text_at(root, "IsTruncated").trim() != "true"
            && quantity == items.len()
            && quantity <= 64;
        if !whole {
            return None;
        }
        let mut bindings = Distributions::new();
        for item in items {
            let (id, address) = (text_at(item, "Id"), text_at(item, "DomainName"));
            let content = is_static(item);
            if !is_id(&id) || text_at(item, "Enabled").trim() != "true" {
                continue;
            }
            if naming == Naming::All || naming == Naming::Dynamic && !content {
                bindings.insert(name(&id), id);
                continue;
            }
            let port = address.strip_prefix("127.0.0.1:").unwrap_or_default();
            let listens = port
                .parse::<u16>()
                .is_ok_and(|n| n >= 1024 && n.to_string() == port);
            if content && listens && bindings.insert(address, id).is_some() {
                return None;
            }
        }
        Some(bindings)
    })
    .ok()
    .flatten()
}

#[test]
fn a_distribution_has_the_name_that_the_policy_gives_it() {
    let origin = |kind: &str| format!("<Origin><DomainName>o.test</DomainName><{kind}/></Origin>");
    let item = |id: &str, port: u16, kind: &str| {
        format!(
            "<DistributionSummary><Id>{id}</Id><DomainName>127.0.0.1:{port}</DomainName><Enabled>true</Enabled><Origins><Quantity>1</Quantity><Items>{}</Items></Origins></DistributionSummary>",
            origin(kind)
        )
    };
    let list = |items: &[String]| {
        format!(
            "<DistributionList xmlns=\"http://cloudfront.amazonaws.com/doc/2020-05-31/\"><IsTruncated>false</IsTruncated><Quantity>{}</Quantity><Items>{}</Items></DistributionList>",
            items.len(),
            items.concat()
        )
        .into_bytes()
    };
    let both = list(&[
        item("EA1", 4001, "S3OriginConfig"),
        item("EB2", 4002, "CustomOriginConfig"),
    ]);
    let read = |naming| {
        bindings(&both, naming)
            .unwrap()
            .into_iter()
            .collect::<Vec<_>>()
    };
    let pair = |a: &str, b: &str| (a.to_owned(), b.to_owned());
    assert_eq!(read(Naming::None), [pair("127.0.0.1:4001", "EA1")]);
    assert_eq!(
        read(Naming::Dynamic),
        [
            pair("127.0.0.1:4001", "EA1"),
            pair("eb2.cloudfront.net", "EB2")
        ]
    );
    let text = |naming| String::from_utf8(in_answer(both.clone(), naming)).unwrap();
    assert!(text(Naming::All).contains("<DomainName>ea1.cloudfront.net</DomainName>"));
    assert!(text(Naming::Dynamic).contains("<DomainName>127.0.0.1:4001</DomainName>"));
    assert!(text(Naming::Dynamic).contains("<DomainName>eb2.cloudfront.net</DomainName>"));
    assert_eq!(in_answer(b"<a".to_vec(), Naming::All), b"<a");
    let twice = list(&[
        item("EA1", 4001, "S3OriginConfig"),
        item("EB2", 4001, "S3OriginConfig"),
    ]);
    assert!(bindings(&twice, Naming::None).is_none());
    assert!(named("x.cloudfront.net") && !named("xcloudfront.net") && !named("127.0.0.1:1"));
}
