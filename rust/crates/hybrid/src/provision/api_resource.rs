//! Deep paths of a REST API.
use super::{
    error::Result,
    template::{Template, parse},
    types::{PATH_TYPE, REST_API},
    value::{Fields, attribute_of, is_null, string, words},
};
use std::collections::{BTreeMap, BTreeSet};

/// How deep the paths of an API can be for the emulator to plan an update of their
/// stack. It looks up the parent of a deeper part with an ID that the parent does not
/// have.
const PLANNED_LEVELS: usize = 3;

/// A part of a path whose place in the API the template states.
#[derive(PartialEq)]
struct Part {
    api: String,
    text: String,
    parent: Parent,
}

#[derive(PartialEq)]
enum Parent {
    Root,
    /// A logical ID.
    Part(String),
    /// A physical ID, which `keep_parents` writes.
    Physical(String),
}

impl Template {
    /// Reads a part, unless anything but the template decides its place or whether it
    /// exists.
    fn part(&self, id: &str) -> Option<Part> {
        let resource = self.resource(id);
        let properties = resource.at("Properties").fields();
        if self.kind(id) != PATH_TYPE
            || !is_null(resource.at("Condition"))
            || !is_null(resource.at("Fn::Transform"))
            || properties.len() != 3
        {
            return None;
        }
        let api = properties.at("RestApiId").at("Ref").text();
        let text = string(properties.at("PathPart"))?;
        if self.kind(api) != REST_API {
            return None;
        }
        let stated = properties.at("ParentId");
        let parent = if let Some(physical) = string(stated) {
            Parent::Physical(physical.into())
        } else if let (root, "RootResourceId") = attribute_of(stated) {
            (root == api).then_some(Parent::Root)?
        } else {
            Parent::Part(string(stated.at("Ref"))?.into())
        };
        let parent = match parent {
            Parent::Part(id) | Parent::Physical(id) if id.is_empty() => Parent::Root,
            parent => parent,
        };
        Some(Part {
            api: api.into(),
            text: text.into(),
            parent,
        })
    }

    fn above(&self, id: &str) -> &str {
        let properties = self.resource(id).at("Properties");
        properties.at("ParentId").at("Ref").text()
    }

    /// Counts the parts of a path of the template from the root to the part.
    fn level<'a>(&'a self, mut id: &'a str) -> usize {
        let mut seen = BTreeSet::new();
        while !is_null(self.resource(id)) && seen.insert(id) {
            id = self.above(id);
        }
        seen.len()
    }

    /// The parts whose parent the emulator cannot plan.
    fn deep_parts(&self) -> Vec<String> {
        let parts = self.selected(&[PATH_TYPE]).into_iter().map(|(id, _)| id);
        parts.filter(|id| self.level(id) > PLANNED_LEVELS).collect()
    }

    /// A path that is too deep for an update by the emulator.
    pub fn has_deep_paths(&self) -> bool {
        !self.deep_parts().is_empty()
    }

    /// Names the parent of each deep part by its physical ID, if the update that leads
    /// from `present` to this template leaves that parent as it is. `ids` are the parts
    /// that the stack has now, by logical ID.
    pub fn keep_parents(&mut self, present: &[u8], ids: &BTreeMap<String, String>) -> Result<bool> {
        let old = parse(present, &self.region)?;
        let mut update = Update {
            now: self,
            old: &old,
            ids,
            kept: BTreeMap::new(),
        };
        // Decide everything before the first change.
        let mut named = Vec::new();
        for id in self.deep_parts() {
            let parent = self.above(&id);
            if update.keeps(parent)
                && let Some(physical) = ids.get(parent)
            {
                named.push((id, physical));
            }
        }
        for (id, physical) in &named {
            if let Some(properties) = self.properties_mut(id) {
                properties.insert("ParentId".into(), words(*physical));
            }
        }
        Ok(!named.is_empty())
    }
}

struct Update<'a> {
    now: &'a Template,
    old: &'a Template,
    ids: &'a BTreeMap<String, String>,
    kept: BTreeMap<String, bool>,
}

impl Update<'_> {
    fn physical(&self, id: &str) -> &str {
        self.ids.get(id).map_or("", String::as_str)
    }

    fn keeps(&mut self, id: &str) -> bool {
        if let Some(result) = self.kept.get(id) {
            return *result;
        }
        self.kept.insert(id.into(), false); // A part cannot be above itself.
        let result = self.stays(id).unwrap_or_default();
        self.kept.insert(id.into(), result);
        result
    }

    fn stays(&mut self, id: &str) -> Option<bool> {
        let now = self.now.part(id)?;
        let mut was = self.old.part(id)?;
        if let (Parent::Part(parent), Parent::Physical(physical)) = (&now.parent, &was.parent)
            && physical == self.physical(parent)
        {
            was.parent = Parent::Part(parent.clone());
        }
        let same = !self.physical(id).is_empty() && now == was;
        Some(
            same && match &now.parent {
                Parent::Part(parent) => self.keeps(parent),
                _ => true,
            },
        )
    }
}
