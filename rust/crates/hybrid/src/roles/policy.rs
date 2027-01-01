//! Policy documents as Go's JSON reader sees them: the last of two equal keys
//! counts, and a list with one text can be the text alone.
use crate::provision::json::Json;
use std::collections::BTreeMap;

pub type Members<'a> = BTreeMap<&'a str, &'a Json>;

/// The members of an object with their exact names. A null is an empty one.
pub fn members(json: Option<&Json>) -> Option<Members<'_>> {
    match json? {
        Json::Null => Some(Members::new()),
        Json::Object(members) => Some(members.iter().map(|(k, v)| (k.as_str(), v)).collect()),
        _ => None,
    }
}

/// A text or a list of texts.
pub fn texts(json: &Json) -> Option<Vec<&str>> {
    let text = |json| match json {
        &Json::Null => Some(""),
        Json::String(text) => Some(text.as_str()),
        _ => None,
    };
    match json {
        Json::Array(items) => items.iter().map(text).collect(),
        one => Some(vec![text(one)?]),
    }
}
