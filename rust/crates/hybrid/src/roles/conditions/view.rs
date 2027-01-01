//! What a policy can see of one request.
use crate::{
    provision::Tags,
    roles::context::{Entries, Entry, absent},
};

pub const REQUEST_TAG: &str = "aws:requesttag/";
pub const RESOURCE_TAG: &str = "aws:resourcetag/";
pub const TAG_KEYS: &str = "aws:tagkeys";
pub const OWNER: &str = "aws:resourceaccount";
pub const REGION: &str = "aws:requestedregion";

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct View {
    pub entries: Entries,
    /// The keys that the request can have and Tenka cannot state. A slash at the end
    /// stands for all keys that start like this.
    pub unknown: Vec<String>,
}

impl View {
    pub fn of(entries: &Entries, unknown: &[&str]) -> Self {
        Self {
            entries: entries.clone(),
            unknown: unknown.iter().map(|key| (*key).to_owned()).collect(),
        }
    }

    #[must_use]
    pub fn without(mut self, unknown: &[&str]) -> Self {
        self.unknown
            .extend(unknown.iter().map(|key| (*key).to_owned()));
        self
    }

    /// Whether the view decides a condition with this key, by its value or because the
    /// request does not have it.
    pub fn tells(&self, key: &str, action: &str) -> bool {
        let unknown = |name: &String| name == key || name.ends_with('/') && key.starts_with(name);
        if self.unknown.iter().any(unknown) {
            return false;
        }
        self.entries.contains_key(key)
            || key == TAG_KEYS
            || key.starts_with(REQUEST_TAG)
            || key.starts_with(RESOURCE_TAG)
            || absent(key, action)
    }

    /// Whether the view has the one text that a variable stands for.
    pub fn names(&self, key: &str) -> bool {
        let values = self.entries.get(key).map(|entry| entry.values.as_slice());
        matches!(values, Some([value]) if !value.contains(['*', '?', '$']))
    }

    /// Adds the tags that a request sets or that its resource has.
    #[must_use]
    pub fn with_tags(&self, prefix: &str, tags: &Tags) -> Self {
        let mut view = self.clone();
        if !tags.complete {
            view.unknown.push(prefix.into());
            if prefix == REQUEST_TAG {
                view.unknown.push(TAG_KEYS.into());
            }
            return view;
        }
        for (name, value) in &tags.values {
            let key = format!("{prefix}{}", name.to_lowercase());
            if view.entries.contains_key(&key) {
                view.unknown.push(key.clone()); // Two tags differ only in case.
            }
            view.entries.insert(key, Entry::text(value));
        }
        for name in &tags.open {
            view.unknown
                .push(format!("{prefix}{}", name.to_lowercase()));
        }
        let names: Vec<_> = tags.values.keys().chain(&tags.open).cloned().collect();
        if prefix == REQUEST_TAG && !names.is_empty() {
            view.entries.insert(TAG_KEYS.into(), Entry::list(names));
        }
        view
    }
}
