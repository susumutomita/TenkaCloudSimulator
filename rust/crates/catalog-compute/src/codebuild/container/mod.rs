//! Builds that run their commands in a container. Everything here takes values
//! and returns values. The crate `tenka-sim-workload` owns the containers.
pub mod course;
pub mod line;
pub mod pattern;
pub mod spec;
#[cfg(test)]
mod tests;
pub(super) mod yaml;
