//! The requests that CloudFormation can make to a service for a change of a stack.
use super::{
    operations::{self, DESCRIBED, TAGGING_PUTS},
    statement::names_action,
    verbs::{Kind, Operations, operations_of, starts_with},
    view::View,
};
use crate::provision::json::folded;
use std::collections::{BTreeMap, BTreeSet};

#[derive(Debug, Default)]
pub struct Requests {
    pub views: Vec<View>,
    pub kinds: BTreeMap<Kind, Vec<usize>>,
    /// The actions whose requests are all in `views`.
    pub described: BTreeMap<String, BTreeSet<Kind>>,
    /// Where the resources that a stack gets have their ARN, as `Subject` has it.
    pub paths: Vec<String>,
}

impl Requests {
    /// Whether `views` has each request for an action. A pattern can name further ones.
    pub fn describes(&self, pattern: &str) -> bool {
        self.described.keys().any(|action| folded(action, pattern))
    }

    fn state(&mut self, service: &str, name: &str, kinds: impl Into<BTreeSet<Kind>>) {
        self.described
            .insert(format!("{service}:{name}"), kinds.into());
    }

    /// Adds the operations for the resources of a type.
    pub fn describe_type(&mut self, service: &str, kind: &str) {
        for name in operations::of(DESCRIBED, kind) {
            if TAGGING_PUTS.contains(name) {
                self.state(service, name, [Kind::Create, Kind::Update, Kind::Change]);
            } else if starts_with(name, "Put") {
                self.state(service, name, [Kind::Use]);
            } else {
                let found = operations_of(name).0.pop();
                self.state(
                    service,
                    name,
                    found.map_or_else(BTreeSet::new, |one| one.kinds),
                );
            }
        }
    }

    pub fn describe(&mut self, service: &str, names: &[&str], kind: &Kind) {
        for name in names {
            self.state(service, name, [kind.clone()]);
        }
    }

    fn of_kind(&self, kind: &Kind) -> &[usize] {
        self.kinds.get(kind).map_or(&[], Vec::as_slice)
    }

    /// The requests that an action pattern names.
    pub fn of(&self, one: &Operations) -> Vec<usize> {
        let mut kinds = &one.kinds;
        let mut views = Vec::new();
        let pattern = std::slice::from_ref(&one.pattern);
        for (action, described) in &self.described {
            if folded(action, &one.pattern) {
                kinds = described;
            } else if described.contains(&Kind::Tagless) && names_action(pattern, action) {
                views = self.of_kind(&Kind::Tagless).to_vec();
            }
        }
        let name = one.pattern.split_once(':').map_or("", |(_, name)| name);
        if starts_with(name, "create") && name.len() > 6 && kinds.contains(&Kind::Create) {
            // CreateUserPool creates no client of a pool.
            for (kind, views) in &self.kinds {
                if matches!(kind, Kind::CreateOf(one) if folded(one, &name[6..])) {
                    return views.clone();
                }
            }
        }
        for kind in kinds {
            views.extend(self.of_kind(kind));
        }
        views
    }

    pub fn add(&mut self, kind: Kind, view: &View) {
        let known = self.views.iter().position(|one| one == view);
        let at = known.unwrap_or_else(|| {
            self.views.push(view.clone());
            self.views.len() - 1
        });
        let views = self.kinds.entry(kind).or_default();
        if !views.contains(&at) {
            views.push(at);
        }
    }
}
