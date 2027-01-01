//! Changes to one answer. An omitted selection differs from an explicit empty list.
extern crate alloc;
use self::alloc::{collections::BTreeSet, string::String, vec::Vec};

pub struct State {
    pub selected: Option<Vec<String>>,
    pub applicable: bool,
    pub reason: String,
}

impl State {
    pub fn revise<'a>(
        mut self,
        options: impl Iterator<Item = &'a str>,
        selected: Option<Vec<String>>,
        applicable: Option<bool>,
        reason: Option<String>,
    ) -> Option<Self> {
        if let Some(ids) = selected {
            let allowed: BTreeSet<_> = options.collect();
            let mut unique = BTreeSet::new();
            for id in &ids {
                if !allowed.contains(id.as_str())
                    || !unique.insert(id)
                    || (id.ends_with("_no") && ids.len() != 1)
                {
                    return None;
                }
            }
            self.selected = Some(ids);
        } else if applicable == Some(false) {
            self.selected = None;
        }
        if let Some(flag) = applicable {
            self.applicable = flag;
            if flag {
                self.reason.clear();
            }
        }
        if let Some(value) = reason {
            self.reason = value;
        }
        if self.applicable {
            if !matches!(self.reason.as_str(), "" | "NONE") {
                return None;
            }
        } else if self.selected.as_ref().is_some_and(|ids| !ids.is_empty()) {
            return None;
        }
        Some(self)
    }
}
