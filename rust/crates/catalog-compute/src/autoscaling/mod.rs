//! Amazon EC2 Auto Scaling: launch configurations, groups and their policies.
//! A group keeps its capacity as a number; no instance runs.
pub mod group;
pub mod launch;
mod serve;
pub(crate) use serve::HOOKS;
