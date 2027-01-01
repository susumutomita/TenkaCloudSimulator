//! What the name of an operation tells about the requests that it stands for.
use crate::provision::json::folded;
use std::collections::BTreeSet;

/// Groups the operations whose requests show a policy the same.
#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub enum Kind {
    /// It has the tags of the new resource.
    Create,
    /// The same for the resources of one type, such as UserPool.
    CreateOf(String),
    /// Sets tags of a new resource, or of one that exists.
    Tag,
    Untag,
    /// It is about a resource that has its tags.
    Use,
    /// The same, but not for a new resource.
    Change,
    /// It is about such a resource and has its new tags.
    Update,
    /// It is about a resource that can belong to anybody.
    Read,
    Pass,
    /// It has no tags.
    Tagless,
    /// Tenka does not know it, for example because another service sends it for the
    /// role.
    Other,
}

const VERBS: [(&str, &[Kind]); 35] = [
    ("Add", &[Kind::Use]),
    ("AddTags", &[Kind::Tag]),
    ("Admin", &[Kind::Use]),
    ("Allocate", &[Kind::Create]),
    ("Associate", &[Kind::Use]),
    ("Attach", &[Kind::Use]),
    ("Cancel", &[Kind::Use]),
    ("Change", &[Kind::Use]),
    ("Create", &[Kind::Create]),
    ("Delete", &[Kind::Use]),
    ("Deregister", &[Kind::Use]),
    ("Describe", &[Kind::Use, Kind::Read]),
    ("Detach", &[Kind::Use]),
    ("Disable", &[Kind::Use]),
    ("Disassociate", &[Kind::Use]),
    ("Enable", &[Kind::Use]),
    ("Get", &[Kind::Use, Kind::Read]),
    ("Import", &[Kind::Create]),
    ("List", &[Kind::Use, Kind::Read]),
    ("Modify", &[Kind::Use]),
    ("Put", &[Kind::Create, Kind::Use, Kind::Update]),
    ("Register", &[Kind::Create]),
    ("Remove", &[Kind::Use]),
    ("RemoveTags", &[Kind::Untag]),
    ("Request", &[Kind::Create]),
    ("Reset", &[Kind::Use]),
    ("Run", &[Kind::Create]),
    ("Set", &[Kind::Use]),
    ("Start", &[Kind::Use]),
    ("Stop", &[Kind::Use]),
    ("Subscribe", &[Kind::Use]),
    ("Tag", &[Kind::Tag]),
    ("Unsubscribe", &[Kind::Use]),
    ("Untag", &[Kind::Untag]),
    ("Update", &[Kind::Use, Kind::Update]),
];

/// An action pattern with the kinds of the requests that it names.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Operations {
    pub pattern: String,
    pub kinds: BTreeSet<Kind>,
}

/// Compares as IAM compares actions.
pub fn starts_with(text: &str, start: &str) -> bool {
    text.get(..start.len())
        .is_some_and(|beginning| folded(beginning, start))
}

/// Divides a pattern for the operations of a service. It is incomplete if the pattern
/// can name operations of any verb, such as *Pool.
pub fn operations_of(pattern: &str) -> (Vec<Operations>, bool) {
    let fixed = pattern.split(['*', '?']).next().unwrap_or_default();
    let verb = VERBS
        .iter()
        .filter(|(name, _)| starts_with(fixed, name))
        .max_by_key(|(name, _)| name.len());
    // Verbs that the wildcard can complete.
    let longer: Vec<_> = VERBS
        .iter()
        .filter(|(name, _)| {
            fixed != pattern && name.len() > fixed.len() && starts_with(name, fixed)
        })
        .collect();
    if let Some(verb) = verb {
        let kinds = longer.into_iter().chain([verb]);
        let one = Operations {
            pattern: pattern.into(),
            kinds: kinds.flat_map(|(_, kinds)| kinds.iter().cloned()).collect(),
        };
        return (vec![one], true);
    }
    if pattern != fixed && pattern != format!("{fixed}*") {
        return (Vec::new(), false);
    }
    // No statement of Tenka allows an operation with another verb.
    let found = longer
        .into_iter()
        .flat_map(|(name, _)| operations_of(&format!("{name}*")).0);
    (found.collect(), true)
}
