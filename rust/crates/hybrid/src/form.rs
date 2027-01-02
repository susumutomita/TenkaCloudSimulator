//! The parameters of a query or a form: names with one or more values, which are
//! encoded in the order of the names.
use percent_encoding::{AsciiSet, NON_ALPHANUMERIC, percent_decode_str, utf8_percent_encode};
use std::collections::BTreeMap;

const STRICT: &AsciiSet = &NON_ALPHANUMERIC
    .remove(b'-')
    .remove(b'_')
    .remove(b'.')
    .remove(b'~');

/// Escapes everything but the unreserved characters, as SigV4 does.
pub fn escape(text: &str) -> String {
    utf8_percent_encode(text, STRICT).to_string()
}

/// Escapes a path but leaves its separators.
pub fn escape_path(path: &str) -> String {
    escape(path).replace("%2F", "/")
}

/// Reads one escaped part of a query. A wrong escape and text that is not UTF-8
/// have no value.
pub fn unescape(text: &str) -> Option<String> {
    let wrong = text.split('%').skip(1).any(|rest| {
        !rest
            .as_bytes()
            .get(..2)
            .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit))
    });
    if wrong {
        return None;
    }
    let plain = text.replace('+', " ");
    percent_decode_str(&plain)
        .decode_utf8()
        .ok()
        .map(Into::into)
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Form(BTreeMap<String, Vec<String>>);

impl Form {
    /// A form with one value for each name.
    pub fn of<'a>(pairs: impl IntoIterator<Item = (&'a str, &'a str)>) -> Self {
        let mut form = Self::default();
        for (name, value) in pairs {
            form.add(name, value);
        }
        form
    }

    pub fn parse(text: &str) -> Option<Self> {
        let mut form = Self::default();
        for part in text.split('&').filter(|part| !part.is_empty()) {
            if part.contains(';') {
                return None;
            }
            let (name, value) = part.split_once('=').unwrap_or((part, ""));
            form.add(&unescape(name)?, &unescape(value)?);
        }
        Some(form)
    }

    pub fn encode(&self) -> String {
        // A space becomes a plus here, and nothing else differs from `escape`.
        let plus = |text: &str| escape(text).replace("%20", "+");
        let parts = self
            .0
            .iter()
            .flat_map(|(name, values)| values.iter().map(move |value| (name, value)))
            .map(|(name, value)| format!("{}={}", plus(name), plus(value)))
            .collect::<Vec<_>>();
        parts.join("&")
    }

    /// The same with `%20`, as SigV4 signs a query.
    pub fn canonical(&self) -> String {
        self.encode().replace('+', "%20")
    }

    /// The first value, or an empty text.
    pub fn get(&self, name: &str) -> &str {
        self.0
            .get(name)
            .and_then(|values| values.first())
            .map_or("", String::as_str)
    }

    pub fn has(&self, name: &str) -> bool {
        self.0.contains_key(name)
    }

    pub fn all(&self, name: &str) -> &[String] {
        self.0.get(name).map_or(&[], Vec::as_slice)
    }

    pub fn set(&mut self, name: impl Into<String>, value: impl Into<String>) {
        self.0.insert(name.into(), vec![value.into()]);
    }

    pub fn add(&mut self, name: &str, value: &str) {
        self.0
            .entry(name.to_owned())
            .or_default()
            .push(value.to_owned());
    }

    pub fn remove(&mut self, name: &str) {
        self.0.remove(name);
    }

    pub fn len(&self) -> usize {
        self.0.len()
    }

    pub fn is_empty(&self) -> bool {
        self.0.is_empty()
    }

    pub fn iter(&self) -> impl Iterator<Item = (&str, &[String])> {
        self.0
            .iter()
            .map(|(name, values)| (name.as_str(), values.as_slice()))
    }
}

#[test]
fn a_form_keeps_its_values_and_sorts_its_names() {
    let form = Form::parse("b=2&a=x+y&a=%2F%20~&c").unwrap();
    assert_eq!(form.encode(), "a=x+y&a=%2F+~&b=2&c=");
    assert_eq!(form.canonical(), "a=x%20y&a=%2F%20~&b=2&c=");
    assert_eq!((form.get("a"), form.all("a").len()), ("x y", 2));
    for wrong in ["a=%2", "a=%zz", "a=%ff", "a=1;b=2"] {
        assert!(Form::parse(wrong).is_none(), "{wrong}");
    }
}
