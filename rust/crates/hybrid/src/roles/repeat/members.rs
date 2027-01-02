//! Reads the members of a request so that no reader can find another meaning.
use crate::provision::json::{self, Json};
use percent_encoding::percent_decode;
use std::collections::BTreeMap;

pub type Members<'a> = BTreeMap<&'a str, &'a Json>;

/// The members of a JSON object. Two with the same name have no meaning, because two
/// readers could choose different ones. Neither have characters that a reader replaces.
pub fn only_members(json: &Json) -> Option<Members<'_>> {
    let Json::Object(list) = json else {
        return None;
    };
    let mut members = Members::new();
    for (name, value) in list {
        let twice = members.insert(name, value).is_some();
        if twice || name.contains(char::REPLACEMENT_CHARACTER) {
            return None;
        }
    }
    Some(members)
}

pub fn read(body: &[u8]) -> Option<Json> {
    Some(json::parse(body)?.json)
}

/// A string that every reader takes for the same characters.
pub fn text(json: &Json) -> Option<&str> {
    match json {
        Json::String(text) if !text.contains(char::REPLACEMENT_CHARACTER) => Some(text),
        _ => None,
    }
}

/// A list of such strings that is not empty.
pub fn texts(json: &Json) -> Option<Vec<&str>> {
    match json {
        Json::Array(items) if !items.is_empty() => items.iter().map(text).collect(),
        _ => None,
    }
}

/// Whether a service that reads forms could find such a parameter in the text of JSON.
/// Then nobody knows which one of the two counts. Before the first separator, there is
/// only the start of the JSON. A reader can also take what is no correct form.
pub fn hides_form(body: &[u8], such: impl Fn(&str) -> bool) -> bool {
    body.split(|byte| b"&;".contains(byte))
        .skip(1)
        .any(|pair| such(&percent_decode(name_of(pair)).decode_utf8_lossy()))
}

/// The start of a pair that can be the name of a parameter.
fn name_of(pair: &[u8]) -> &[u8] {
    let mut end = 0;
    loop {
        end += match &pair[end..] {
            [b'%', high, low, ..] if high.is_ascii_hexdigit() && low.is_ascii_hexdigit() => 3,
            [byte, ..] if byte.is_ascii_alphanumeric() || b"_.-".contains(byte) => 1,
            _ => return &pair[..end],
        };
    }
}
