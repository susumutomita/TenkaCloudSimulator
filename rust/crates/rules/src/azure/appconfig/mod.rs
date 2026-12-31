//! Single-record rules for Azure App Configuration.
use alloc::{collections::BTreeMap, string::String};

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Fields {
    pub content_type: Option<String>,
    pub value: Option<String>,
    pub tags: BTreeMap<String, Option<String>>,
    pub description: Option<String>,
}

#[derive(Debug, PartialEq, Eq)]
pub struct Record {
    pub fields: Fields,
    pub locked: bool,
    pub etag: String,
    pub modified: i64,
}

#[derive(Debug)]
pub enum Action {
    Get,
    Put(Fields),
    Delete,
    Lock(bool),
}

#[derive(Default)]
pub struct Conditions<'a> {
    pub if_match: &'a str,
    pub if_none_match: &'a str,
}

#[derive(Debug, PartialEq, Eq)]
pub enum Refusal {
    Invalid(&'static str),
    NotFound,
    Precondition,
    Unchanged,
    Locked,
    TooLarge,
    OverQuota,
}

fn valid(text: &str) -> bool {
    !text.contains('\0') && text.chars().count() <= 256
}

pub fn address<'a>(key: &str, label: &'a str) -> Result<&'a str, Refusal> {
    if matches!(key, "" | "." | "..") || key.contains('%') || !valid(key) {
        return Err(Refusal::Invalid("key"));
    }
    if label == "\0" {
        return Ok("");
    }
    if !valid(label) {
        return Err(Refusal::Invalid("label"));
    }
    Ok(label)
}

impl Fields {
    pub fn size(&self, key: &str, label: &str) -> Result<usize, Refusal> {
        let mut bytes = key.len() + label.len();
        for text in [&self.content_type, &self.description, &self.value]
            .into_iter()
            .flatten()
        {
            bytes += text.len();
        }
        for (name, value) in &self.tags {
            let value = value.as_deref().unwrap_or_default();
            if !valid(name) || !valid(value) {
                return Err(Refusal::Invalid("tags"));
            }
            bytes += name.len() + value.len();
        }
        if bytes > 10240 {
            return Err(Refusal::TooLarge);
        }
        Ok(bytes)
    }
}

fn matches_tag(header: &str, old: Option<&Record>) -> Option<bool> {
    let mut result = None;
    for tag in header
        .split(',')
        .map(|s| s.trim().trim_matches('"'))
        .filter(|s| !s.is_empty())
    {
        if old.is_some_and(|r| tag == "*" || tag == r.etag) {
            return Some(true);
        }
        result = Some(false);
    }
    result
}

pub enum Change {
    Keep,
    End,
    Save(Fields, bool),
}

pub fn decide(
    action: Action,
    old: Option<&Record>,
    conditions: Conditions<'_>,
) -> Result<Change, Refusal> {
    if old.is_none() && matches!(action, Action::Get | Action::Lock(_)) {
        return Err(Refusal::NotFound);
    }
    if matches_tag(conditions.if_match, old) == Some(false) {
        return Err(Refusal::Precondition);
    }
    if matches_tag(conditions.if_none_match, old) == Some(true) {
        return Err(if matches!(action, Action::Get) {
            Refusal::Unchanged
        } else {
            Refusal::Precondition
        });
    }
    match (action, old) {
        (Action::Lock(on), Some(r)) if on != r.locked => Ok(Change::Save(r.fields.clone(), on)),
        (Action::Put(_) | Action::Delete, Some(r)) if r.locked => Err(Refusal::Locked),
        (Action::Put(fields), _) => Ok(Change::Save(fields, false)),
        (Action::Delete, Some(_)) => Ok(Change::End),
        _ => Ok(Change::Keep),
    }
}
