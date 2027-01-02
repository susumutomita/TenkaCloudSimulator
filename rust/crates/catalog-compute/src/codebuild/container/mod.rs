//! Builds that run their commands in a container. Everything here takes values
//! and returns values. The crate `tenka-sim-workload` owns the containers.
pub mod course;
pub mod line;
pub mod pattern;
pub mod settle;
pub mod spec;
pub mod store;
#[cfg(test)]
mod tests;
pub(super) mod yaml;

/// The name of the role session that a request was signed with. The host puts
/// it into the extensions of the request. A build that starts another one is
/// known by it.
#[derive(Clone, Debug)]
pub struct RoleSession(pub String);
