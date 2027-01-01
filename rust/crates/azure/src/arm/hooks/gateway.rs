//! Application gateways and their web application firewall policies.
use super::Check;
use crate::arm::related::Derive;

pub(super) const GATEWAY: &str = "Microsoft.Network/applicationGateways";

pub(super) fn rule(_: &str) -> Option<Check> {
    None
}

pub(super) fn derived(_: &str, _: &str) -> Option<Derive> {
    None
}
