//! Botocore REST templates. Match the escaped segments before decoding labels,
//! and keep repeated values ordered for list-shaped HTTP bindings.
pub(crate) mod date;
mod input;
pub use input::{input, scalar};
#[cfg(test)]
mod tests;

use crate::model::Http;
use http::Request;
use percent_encoding::percent_decode_str;
use std::collections::BTreeMap;
type Query = BTreeMap<String, Vec<String>>;

pub struct Route {
    pub op: String,
    pub literals: usize,
    method: String,
    segments: Vec<String>,
    query: BTreeMap<String, String>,
}

fn escapes_valid(text: &str) -> bool {
    text.split('%')
        .skip(1)
        .all(|part| part.len() >= 2 && part.as_bytes()[..2].iter().all(u8::is_ascii_hexdigit))
}
fn query(req: &Request<Vec<u8>>, mut invalid: impl FnMut(&str, usize)) -> Query {
    let mut result = Query::new();
    let encoded = req.uri().query().unwrap_or_default();
    // Go URL.Query returns an empty map when the entire field count
    // exceeds net/url's default limit, including empty or malformed fields.
    if encoded.matches('&').count() >= 10_000 {
        return result;
    }
    for field in encoded.split('&') {
        // URL.Query discards only the malformed pair, unlike ParseQuery's error.
        if field.is_empty() || field.contains(';') || !escapes_valid(field) {
            continue;
        }
        if let Some((name, value)) = form_urlencoded::parse(field.as_bytes()).next() {
            let values = result.entry(name.to_string()).or_default();
            if value.contains(char::REPLACEMENT_CHARACTER)
                && percent_decode_str(field.split_once('=').map_or("", |(_, v)| v))
                    .decode_utf8()
                    .is_err()
            {
                invalid(&name, values.len());
            }
            values.push(value.into_owned());
        }
    }
    result
}
pub struct Bindings<'a> {
    method: &'a str,
    path: Vec<&'a str>,
    query: Query,
}
impl<'a> Bindings<'a> {
    pub fn new(req: &'a Request<Vec<u8>>) -> Self {
        let path = req.uri().path();
        let path = path.strip_prefix('/').unwrap_or(path);
        Self {
            method: req.method().as_str(),
            path: if path.is_empty() {
                vec![]
            } else {
                path.split('/').collect()
            },
            query: query(req, |_, _| {}),
        }
    }
}
impl Route {
    pub fn parse(op: &str, http: &Http) -> Self {
        let uri = http.request_uri.as_str();
        let (path, params) = uri.split_once('?').unwrap_or((uri, ""));
        let mut segments: Vec<String> = path
            .split('/')
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .collect();
        let mut literals = segments.iter().filter(|s| !s.starts_with('{')).count();
        if path.len() > 1 && path.ends_with('/') {
            segments.push(String::new());
        }
        let mut query = BTreeMap::new();
        if !params.is_empty() {
            for pair in params.split('&') {
                let (k, v) = pair.split_once('=').unwrap_or((pair, ""));
                query.insert(k.into(), v.into());
                literals += 1;
            }
        }
        Self {
            op: op.into(),
            method: http.method.clone(),
            segments,
            literals,
            query,
        }
    }
    pub fn matches(&self, b: &Bindings<'_>) -> Option<BTreeMap<String, String>> {
        self.decode(b, |_| {})
    }
    fn decode(
        &self,
        b: &Bindings<'_>,
        mut invalid: impl FnMut(&str),
    ) -> Option<BTreeMap<String, String>> {
        if b.method != self.method {
            return None;
        }
        for (name, required) in &self.query {
            let values = b.query.get(name)?;
            if !required.is_empty() && (values.len() != 1 || values[0] != *required) {
                return None;
            }
        }
        let mut labels = BTreeMap::new();
        let mut pos = 0;
        for (index, segment) in self.segments.iter().enumerate() {
            let name = segment.strip_prefix('{');
            let greedy = name.and_then(|s| s.strip_suffix("+}"));
            let end = if greedy.is_some() {
                // Reserve exactly one segment per remaining template segment.
                b.path.len().checked_sub(self.segments.len() - index - 1)?
            } else {
                pos + 1
            };
            if end <= pos {
                return None;
            }
            let parts = b.path.get(pos..end)?;
            pos = end;
            let joined;
            let raw = if parts.len() == 1 {
                parts[0]
            } else {
                joined = parts.join("/");
                &joined
            };
            if !escapes_valid(raw) {
                return None;
            }
            let decoded = percent_decode_str(raw).decode_utf8_lossy();
            if let Some(name) = name {
                if decoded.is_empty() {
                    return None;
                }
                let key = greedy.unwrap_or_else(|| name.strip_suffix('}').unwrap_or(name));
                if decoded.contains(char::REPLACEMENT_CHARACTER)
                    && percent_decode_str(raw).decode_utf8().is_err()
                {
                    invalid(key);
                }
                labels.insert(key.into(), decoded.into_owned());
            } else if decoded != segment.as_str() {
                return None;
            }
        }
        (pos == b.path.len()).then_some(labels)
    }
}
