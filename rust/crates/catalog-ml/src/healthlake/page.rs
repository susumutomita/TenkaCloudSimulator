//! The Bundle that answers a search.
use super::search::Search;
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{form::Form, raw::Raw};

/// The matches of one page. They are ordered by id, so a page starts after
/// the last id of the one before it.
pub struct Page<'a> {
    search: Search<'a>,
    entries: Vec<(String, Raw)>,
    total: usize,
    more: bool,
}

impl<'a> Page<'a> {
    pub fn new(search: Search<'a>) -> Self {
        Self {
            search,
            entries: Vec::new(),
            total: 0,
            more: false,
        }
    }

    /// Take the next resource in the order of the ids. False when the page
    /// needs no other one.
    pub fn take(&mut self, id: String, resource: Raw) -> bool {
        let before = id <= self.search.after;
        if before && !self.search.accurate || !self.search.selects(&resource) {
            return true;
        }
        self.total += 1;
        if before {
            return true;
        }
        if self.entries.len() == self.search.count {
            self.more = true;
            return self.search.accurate;
        }
        self.entries.push((id, resource));
        true
    }

    /// The searchset Bundle. Its links are searches with GET, also for a
    /// search with POST, because clients follow them with GET.
    pub fn bundle(self, address: &str) -> Raw {
        let object = |members: Vec<(&str, Raw)>| {
            let members = members
                .into_iter()
                .map(|(name, value)| (name.into(), value));
            Raw::Object(members.collect())
        };
        let text = |text: &str| Raw::String(text.into());
        let relation = |name: &str, parameters: &Form| {
            object(vec![
                ("relation", text(name)),
                ("url", Raw::String(link(address, parameters))),
            ])
        };
        let mut links = vec![relation("self", self.search.parameters)];
        if let Some((last, _)) = self.entries.last().filter(|_| self.more) {
            let mut next = self.search.parameters.clone();
            next.insert(b"page".to_vec(), vec![last.clone().into_bytes()]);
            links.push(relation("next", &next));
        }
        let mut bundle = BTreeMap::from([
            ("resourceType".to_owned(), text("Bundle")),
            ("type".to_owned(), text("searchset")),
            ("link".to_owned(), Raw::Array(links)),
        ]);
        if self.search.accurate {
            bundle.insert("total".into(), Raw::Number(self.total.to_string()));
        }
        if !self.entries.is_empty() {
            let entries = self.entries.into_iter().map(|(id, resource)| {
                object(vec![
                    ("fullUrl", Raw::String(format!("{address}/{id}"))),
                    ("resource", resource),
                    ("search", object(vec![("mode", text("match"))])),
                ])
            });
            bundle.insert("entry".into(), Raw::Array(entries.collect()));
        }
        Raw::Object(bundle)
    }
}

fn link(address: &str, parameters: &Form) -> String {
    let escape = |bytes: &[u8]| {
        let mut out = String::new();
        for &byte in bytes {
            match byte {
                b' ' => out.push('+'),
                b'-' | b'_' | b'.' | b'~' => out.push(byte.into()),
                _ if byte.is_ascii_alphanumeric() => out.push(byte.into()),
                _ => out.push_str(&format!("%{byte:02X}")),
            }
        }
        out
    };
    let pairs = parameters
        .iter()
        .flat_map(|(name, values)| values.iter().map(move |value| (name, value)))
        .map(|(name, value)| format!("{}={}", escape(name), escape(value)))
        .collect::<Vec<_>>();
    if pairs.is_empty() {
        return address.into();
    }
    format!("{address}?{}", pairs.join("&"))
}
