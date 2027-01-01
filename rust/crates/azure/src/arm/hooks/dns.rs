//! DNS zones, private DNS zones, their record sets and network links.
use super::Check;
use crate::arm::related::Derive;

pub(super) fn rule(_: &str) -> Option<Check> {
    None
}

pub(super) fn derived(_: &str, _: &str) -> Option<Derive> {
    None
}
