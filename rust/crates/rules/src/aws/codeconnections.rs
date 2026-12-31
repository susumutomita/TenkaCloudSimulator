//! The host supplies exact configured names. Both endpoint names share this rule.
use alloc::{collections::BTreeSet, string::String};

pub enum Event<'a> {
    Create,
    Startup { status: Option<&'a str> },
}

pub fn make_available(
    configured: &BTreeSet<String>,
    name: &str,
    provider: Option<&str>,
    event: Event<'_>,
) -> bool {
    matches!(
        event,
        Event::Create
            | Event::Startup {
                status: Some("PENDING")
            }
    ) && provider == Some("GitHub")
        && configured.contains(name)
}

pub fn valid_source(provider: bool, host: bool) -> bool {
    provider ^ host
}
