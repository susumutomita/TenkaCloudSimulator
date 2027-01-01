use super::{hooks, spec};

/// A hook that is missing here answers 501 in front of the user, so the list
/// of what is not ported yet is written down.
#[test]
fn every_declared_hook_has_a_counterpart() {
    assert_eq!(hooks::missing(), Vec::<String>::new());
    assert!(spec::types().count() > 50);
}
